package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type coverageRow struct {
	Kind   string   `json:"kind"`
	ID     string   `json:"id"`
	Covers []string `json:"covers,omitempty"`
	Source []string `json:"source,omitempty"`
	Quote  string   `json:"quote,omitempty"`
	Title  string   `json:"title,omitempty"`
	Tests  []string `json:"tests,omitempty"`

	Body json.RawMessage `json:"body,omitempty"`
}

type coverageIn struct {
	Run    string        `json:"run"`
	Ticket string        `json:"ticket"`
	Rows   []coverageRow `json:"rows"`
}

var coverageKinds = map[string]bool{
	"requirement": true, "funcreq": true, "claim": true,
}

func putCoverage(db *DB, mu *sync.Mutex, w http.ResponseWriter, r *http.Request) {
	var in coverageIn
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not json"})
		return
	}
	if len(in.Rows) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no rows"})
		return
	}
	var refused []string
	written := 0
	savedAt := float64(time.Now().UnixNano()) / 1e9
	mu.Lock()
	defer mu.Unlock()
	for _, coverageRow := range in.Rows {
		kind := strings.TrimSpace(strings.ToLower(coverageRow.Kind))
		rid := strings.TrimSpace(coverageRow.ID)
		if !coverageKinds[kind] || rid == "" {
			refused = append(refused, fmt.Sprintf("%s/%s", coverageRow.Kind, coverageRow.ID))
			continue
		}

		_, err := db.ExecContext(r.Context(), `
			INSERT INTO coverage (at, run, ticket, kind, rid, covers, source, quote, title, tests, body)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT (run, kind, rid) DO UPDATE SET
			  at=excluded.at, ticket=excluded.ticket, covers=excluded.covers,
			  source=excluded.source, quote=excluded.quote, title=excluded.title,
			  tests=CASE WHEN excluded.tests <> '' THEN excluded.tests ELSE coverage.tests END,
			  body=excluded.body`,
			savedAt, in.Run, in.Ticket, kind, rid, strings.Join(coverageRow.Covers, " "),
			strings.Join(coverageRow.Source, " "), coverageRow.Quote, coverageRow.Title,
			strings.Join(coverageRow.Tests, " "), string(coverageRow.Body))
		if err != nil {
			refused = append(refused, fmt.Sprintf("%s/%s: %v", kind, rid, err))
			continue
		}
		written++
	}
	sort.Strings(refused)
	reply := map[string]any{"written": written}
	if len(refused) > 0 {
		reply["refused"] = refused
	}
	writeJSON(w, http.StatusOK, reply)
}

func getCoverage(db *DB, mu *sync.Mutex, w http.ResponseWriter, r *http.Request) {
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	run := strings.TrimSpace(r.URL.Query().Get("run"))

	const cols = `SELECT at, run, ticket, kind, rid, covers, source,
	                     quote, title, tests, body FROM coverage `
	var (
		rows *sql.Rows
		err  error
	)
	mu.Lock()
	switch {
	case run != "":
		rows, err = db.QueryContext(r.Context(), cols+`WHERE run = ? ORDER BY kind, rid`, run)
	case ticket != "":
		rows, err = db.QueryContext(r.Context(), cols+`WHERE ticket = ? ORDER BY kind, rid`, ticket)
	default:
		rows, err = db.QueryContext(r.Context(), cols+`ORDER BY kind, rid`)
	}
	mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer func() { _ = rows.Close() }()
	records := []map[string]any{}
	for rows.Next() {
		var at float64
		var run, ticket, kind, rid, covers, source, quote, title, tests, body sql.NullString
		var atv float64
		if err := rows.Scan(&atv, &run, &ticket, &kind, &rid, &covers, &source,
			&quote, &title, &tests, &body); err != nil {
			continue
		}
		at = atv
		record := map[string]any{
			"at": at, "run": run.String, "ticket": ticket.String,
			"kind": kind.String, "id": rid.String,
			"covers": strings.Fields(covers.String),
			"quote":  quote.String, "title": title.String,
			"source": strings.Fields(source.String),
			"tests":  strings.Fields(tests.String),
		}
		if body.String != "" {
			record["body"] = json.RawMessage(body.String)
		}
		records = append(records, record)
	}

	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": records})
}
