package main

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ngavrish/ammit/adapters/statestore"
)

const compatSchema = `
CREATE OR REPLACE FUNCTION jnum(j jsonb) RETURNS double precision
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE jsonb_typeof(j)
    WHEN 'number' THEN (j #>> '{}')::double precision
    WHEN 'boolean' THEN CASE WHEN j = 'true'::jsonb THEN 1 ELSE 0 END
    WHEN 'string' THEN CASE WHEN (j #>> '{}') ~ '^\s*[-+]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][-+]?[0-9]+)?\s*$'
                            THEN (j #>> '{}')::double precision END
  END
$$;
CREATE OR REPLACE FUNCTION round(x double precision, n integer) RETURNS double precision
LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE AS $$
DECLARE
  k integer;
  m bigint;
  exact numeric;
BEGIN
  IF x IS NULL OR n IS NULL THEN RETURN NULL; END IF;
  IF x = 0 OR x <> x OR abs(x) = 'Infinity'::float8 OR abs(x) >= 4503599627370496 THEN RETURN x; END IF;
  IF n > 30 THEN n := 30; END IF;
  IF n <= 0 THEN
    RETURN trunc(x + CASE WHEN x < 0 THEN -0.5 ELSE 0.5 END);
  END IF;
  -- The double's exact decimal value, as SQLite rounds it: m * 2^-k with m
  -- a 54-bit integer, carried to thirty places. x::numeric keeps fifteen
  -- digits, and 114.55 - which is 114.5499999999999972 - rounded up.
  k := 53 - floor(ln(abs(x)) / ln(2))::integer;
  m := (x * power(2::float8, k))::bigint;
  exact := m::numeric * 1e30 / (2::numeric ^ k) / 1e30;
  RETURN round(exact, n)::double precision;
END
$$;
CREATE OR REPLACE FUNCTION lead_int(t text) RETURNS bigint
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE WHEN t IS NULL THEN NULL
              ELSE coalesce(substring(t from '^\s*([-+]?[0-9]{1,18})')::bigint, 0) END
$$;
-- Which schema this database was brought to, and when: written on every start
-- that changed it, read by nobody but a person asking.
CREATE TABLE IF NOT EXISTS ammit_schema (
    version bigint PRIMARY KEY,
    at      double precision NOT NULL
);
-- Where archive() moves finished runs: the same tables, in their own schema,
-- in the same database. Nothing is deleted; a run older than retention.days is
-- one "SELECT ... FROM archive.events" away.
CREATE SCHEMA IF NOT EXISTS archive;`

const schemaVersion = 1

var schemaSteps = map[int]string{}

var columnAdds = []string{
	`ALTER TABLE calls ADD COLUMN IF NOT EXISTS why TEXT DEFAULT ''`,

	`ALTER TABLE calls ADD COLUMN IF NOT EXISTS request TEXT DEFAULT ''`,

	`ALTER TABLE calls ADD COLUMN IF NOT EXISTS adhoc bigint`,

	`ALTER TABLE results ADD COLUMN IF NOT EXISTS classname TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE results ADD COLUMN IF NOT EXISTS seconds double precision`,

	`ALTER TABLE judgements ADD COLUMN IF NOT EXISTS member TEXT`,
	`ALTER TABLE judgements ADD COLUMN IF NOT EXISTS member_name TEXT`,
	`ALTER TABLE judgements ADD COLUMN IF NOT EXISTS via TEXT`,
}

func migrate() error {

	if statestore.Embedded {
		return statestore.Migrate(db.DB, compatSchema, schema, watchdogSchema, actionsSchema,
			kbSchema, kbDocsSchema, productSchema, searchSchema, strings.Join(columnAdds, ";\n"))
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	const lockKey = 0x616d6d6974
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, lockKey) }()
	for _, ddl := range []struct{ name, sql string }{
		{"compat", compatSchema},
		{"tables", schema},
		{"watchdog", watchdogSchema},
		{"ticket actions", actionsSchema},
		{"knowledge base", kbSchema},
		{"knowledge base documents", kbDocsSchema},
		{"product manifests", productSchema},
		{"search", searchSchema},
	} {
		if _, err := conn.ExecContext(ctx, ddl.sql); err != nil {
			return fmt.Errorf("could not make the %s: %w", ddl.name, err)
		}
	}

	for _, add := range columnAdds {
		if _, err := conn.ExecContext(ctx, add); err != nil {
			return fmt.Errorf("%s: %w", add, err)
		}
	}
	var have int
	_ = conn.QueryRowContext(ctx, `SELECT coalesce(max(version),0) FROM ammit_schema`).Scan(&have)
	for version := have + 1; version <= schemaVersion; version++ {
		if step, ok := schemaSteps[version]; ok {
			if _, err := conn.ExecContext(ctx, step); err != nil {
				return fmt.Errorf("schema step %d: %w", version, err)
			}
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO ammit_schema (version, at) VALUES ($1, $2)
		                                   ON CONFLICT (version) DO NOTHING`, version, nowWall()); err != nil {
			return err
		}
		log.Printf("ammit: database brought to schema %d", version)
	}
	return ensurePartitions(ctx, time.Now())
}

var (
	partMu   sync.Mutex
	partMade = map[string]bool{}
)

func monthOf(t time.Time) (string, float64, float64) {
	t = t.UTC()
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	next := first.AddDate(0, 1, 0)
	return fmt.Sprintf("events_y%04dm%02d", first.Year(), int(first.Month())),
		float64(first.Unix()), float64(next.Unix())
}

func ensurePartitions(ctx context.Context, t time.Time) error {
	if statestore.Embedded {
		return nil
	}
	for _, month := range []time.Time{t, t.UTC().AddDate(0, 1, 0)} {
		if err := ensurePartition(ctx, month); err != nil {
			return err
		}
	}
	return nil
}

func ensurePartition(ctx context.Context, month time.Time) error {
	partition, from, until := monthOf(month)
	partMu.Lock()
	defer partMu.Unlock()
	if partMade[partition] {
		return nil
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_inherits i
	                        JOIN pg_class c ON c.oid = i.inhrelid
	                        JOIN pg_class p ON p.oid = i.inhparent
	                        WHERE p.relname = 'events' AND c.relname = ?`, partition).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		fromText, untilText := strconv.FormatFloat(from, 'f', -1, 64), strconv.FormatFloat(until, 'f', -1, 64)
		txn, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for _, statement := range []string{
			`CREATE TABLE IF NOT EXISTS ` + partition + ` (LIKE events INCLUDING DEFAULTS INCLUDING CONSTRAINTS)`,
			`INSERT INTO ` + partition + ` SELECT * FROM events_default WHERE at >= ` + fromText + ` AND at < ` + untilText,
			`DELETE FROM events_default WHERE at >= ` + fromText + ` AND at < ` + untilText,
			`ALTER TABLE events ATTACH PARTITION ` + partition + ` FOR VALUES FROM (` + fromText + `) TO (` + untilText + `)`,
		} {
			if _, err := txn.ExecContext(ctx, statement); err != nil {
				_ = txn.Rollback()
				return fmt.Errorf("could not make the events table %s: %w", partition, err)
			}
		}
		if err := txn.Commit(); err != nil {
			return err
		}
		log.Printf("ammit: events for %s go to %s", time.Unix(int64(from), 0).UTC().Format("2006-01"), partition)
	}
	partMade[partition] = true
	return nil
}
