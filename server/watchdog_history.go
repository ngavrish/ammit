package main

import (
	"database/sql"
	"fmt"
	"io"
	"strings"
	"time"
)

func watchdogHistory(out io.Writer, dsn string, days float64, conf Config) error {

	var err error
	_, db, err = openPools(dsn)
	if err != nil {
		return err
	}
	since := float64(time.Now().Add(-time.Duration(days*24) * time.Hour).Unix())
	runRows, err := db.Query(`SELECT run FROM runs WHERE started > ? ORDER BY started`, since)
	if err != nil {
		return err
	}
	var runs []string
	for runRows.Next() {
		var r string
		if runRows.Scan(&r) == nil {
			runs = append(runs, r)
		}
	}
	_ = runRows.Err()
	closeRows(runRows)
	drops, waits := 0, 0
	for _, run := range runs {
		facts, err := readRunFacts(run)
		if err != nil {
			continue
		}

		facts.seenAt = facts.finished + 40
		when := time.Unix(int64(facts.started), 0).UTC().Format("2006-01-02 15:04")
		drop, why := classifyDrop(facts, conf)

		if gap, phase, ok := longestStall(run, endOf(facts)); ok {
			limit, has := conf.num("limits", "wait")
			if own, hasOwn := conf.num("limits", "wait_"+phase); hasOwn {
				limit, has = own, true
			}
			if has && gap > limit {
				waits++
				_, _ = fmt.Fprintf(out, "%s  %s  %-9s %-8s  WAIT   no progress for %.0fs in %s (limit %.0fs)\n",
					when, shortRun(run), facts.name, orDash(facts.verdict), gap, orDash(phase), limit)
			}
		}
		if drop == nil {
			_, _ = fmt.Fprintf(out, "%s  %s  %-9s %-8s  skip   %s\n", when, shortRun(run), facts.name,
				orDash(facts.verdict), why)
			continue
		}
		drops++
		_, _ = fmt.Fprintf(out, "%s  %s  %-9s %-8s  DROP   cause=%s  resume_from=%s  mode=%s\n",
			when, shortRun(run), facts.name, orDash(facts.verdict), drop.cause, orDash(drop.phase), orDash(drop.mode))
		for _, evidenceLine := range drop.evidence[1:] {
			if len(evidenceLine) > 160 {
				evidenceLine = evidenceLine[:160]
			}
			_, _ = fmt.Fprintf(out, "      %s\n", strings.ReplaceAll(evidenceLine, "\n", " "))
		}
	}
	_, _ = fmt.Fprintf(out, "%d run(s), %d drop(s), %d wait(s)\n", len(runs), drops, waits)
	return nil
}

func longestStall(run string, until float64) (float64, string, bool) {
	var gap float64
	var phase sql.NullString
	err := db.QueryRow(`SELECT gap, phase FROM (
	        SELECT at - lag(at) OVER (ORDER BY at) AS gap,
	               lag(phase) OVER (ORDER BY at) AS phase
	        FROM events WHERE run=? AND at <= ? AND kind IN ('`+strings.Join(wdProgress, "','")+`'))
	      AS g WHERE gap IS NOT NULL ORDER BY gap DESC LIMIT 1`, run, until).Scan(&gap, &phase)
	if err != nil {
		return 0, "", false
	}
	return gap, phase.String, true
}

func endOf(f *runFacts) float64 {
	if f.open {
		return wdNow()
	}
	return f.finished
}
