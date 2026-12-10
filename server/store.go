package main

import (
	"encoding/json"
	"log"
	"time"
)

type event map[string]any

func (e event) s(key string) string {
	if str, ok := e[key].(string); ok {
		return str
	}
	return ""
}

func (e event) f(key string) float64 {
	if number, ok := e[key].(float64); ok {
		return number
	}
	return 0
}

func store(e event) {
	asked := nowWall()
	mu.Lock()
	defer mu.Unlock()

	if waited := nowWall() - asked; waited > deafAfter() {
		log.Printf("ammit: a %s record waited %.0fs for the writer; "+
			"re-arming the absence clock", e.s("kind"), waited)
		rearmAbsence()
	}

	e, _ = recordOf(e)

	noNUL(e)
	eventAt := e.f("at")
	if eventAt == 0 {
		eventAt = float64(time.Now().UnixNano()) / 1e9
	}
	payload, _ := json.Marshal(e)
	var id int64
	err := db.QueryRow(
		`INSERT INTO events (at, kind, run, phase, session, agent, branch, payload)
		 VALUES (?,?,?,?,?,?,?,?) RETURNING id`,
		eventAt, e.s("kind"), e.s("run"), e.s("phase"), e.s("session"), e.s("agent"),
		e.s("branch"), string(payload)).Scan(&id)
	if err != nil {
		log.Printf("ammit: could not keep an event: %v", err)
		return
	}
	lift(id, eventAt, e)
	noteSkip("indexEvent", indexEvent(id, eventAt, e))

	if run := e.s("run"); run != "" && e.s("kind") != "run_start" {
		logExec(db.Exec(`INSERT INTO runs (run, name, started) VALUES (?,?,?)
		         ON CONFLICT DO NOTHING`,
			run, run, eventAt))
	}

	switch e.s("kind") {
	case "run_start":

		logExec(db.Exec(`UPDATE queue SET run = ? WHERE id = (
		           SELECT id FROM queue WHERE name = ? AND state = 'running'
		             AND coalesce(run,'') = '' ORDER BY id LIMIT 1)`,
			e.s("run"), e.s("name")))

		closeResumesStarted(e.s("run"), eventAt)

		var superseded []string
		if openRows, err := db.Query(`SELECT run FROM runs WHERE name=? AND run<>? AND finished IS NULL`,
			e.s("name"), e.s("run")); err == nil {
			for openRows.Next() {
				var old string
				if openRows.Scan(&old) == nil {
					superseded = append(superseded, old)
				}
			}
			_ = openRows.Err()
			closeRows(openRows)
		}
		logExec(db.Exec(`UPDATE runs SET finished=?, verdict='BLOCKED',
		         summary='superseded: a newer run of this ticket started'
		         WHERE name=? AND run<>? AND finished IS NULL`,
			eventAt, e.s("name"), e.s("run")))
		if len(superseded) > 0 {
			go stopSuperseded(e.s("name"), superseded)
		}

		logExec(db.Exec(`INSERT INTO runs (run, name, started) VALUES (?,?,?)
		         ON CONFLICT(run) DO UPDATE SET name=excluded.name,
		                                        started=excluded.started`,
			e.s("run"), e.s("name"), eventAt))
	case "flow":
		phases, _ := json.Marshal(e["phases"])
		logExec(db.Exec(`INSERT INTO flows (run, at, mode, phases)
		         VALUES (?,?,?,?)
		         ON CONFLICT (run) DO UPDATE SET at=excluded.at, mode=excluded.mode,
		                                        phases=excluded.phases`,
			e.s("run"), eventAt, e.s("mode"), string(phases)))
	case "run_end":
		logExec(db.Exec(`UPDATE runs SET finished=?, verdict=?, summary=? WHERE run=?`,
			eventAt, e.s("verdict"), e.s("summary"), e.s("run")))
		logExec(db.Exec(`UPDATE queue SET state='done', finished=? WHERE run=?`, eventAt, e.s("run")))
		closeStopsOf(e.s("run"), eventAt)

		go func(run, verdict, summary string) {
			noteSkip("judgeEmptyRun", judgeEmptyRun(run, verdict, summary))
		}(e.s("run"), e.s("verdict"), e.s("summary"))

		go func(run, name, verdict, summary string) {
			noteSkip("judgeRunEnd", judgeRunEnd(run, name, verdict, summary))
		}(e.s("run"), e.s("name"), e.s("verdict"), e.s("summary"))
	case "gate":

		var round int
		settleScan(db.QueryRow(`SELECT count(*) FROM gates WHERE run=? AND phase=? AND
		             coalesce(branch,'')=?`, e.s("run"), e.s("phase"),
			e.s("branch")).Scan(&round))
		logExec(db.Exec(`INSERT INTO gates (at, run, phase, branch, verdict, findings,
		         round, seconds) VALUES (?,?,?,?,?,?,?,?)`,
			eventAt, e.s("run"), e.s("phase"), e.s("branch"), e.s("verdict"),
			int(e.f("findings")), round+1, e.f("seconds")))
	case "call":

		input, _ := e["input"].(map[string]any)
		kind, target, signature := classify(e.s("tool"), input)
		var repeat, onTarget int
		settleScan(db.QueryRow(`SELECT count(*) FROM calls WHERE run=? AND signature=?`,
			e.s("run"), signature).Scan(&repeat))
		if target != "" {
			settleScan(db.QueryRow(`SELECT count(*) FROM calls WHERE run=? AND target=?`,
				e.s("run"), target).Scan(&onTarget))
		}
		ok := 1
		if passed, isBool := e["ok"].(bool); isBool && !passed {
			ok = 0
		}
		var adhoc any
		if adhocFlag, isBool := e["adhoc"].(bool); isBool {
			adhoc = 0
			if adhocFlag {
				adhoc = 1
			}
		}
		logExec(db.Exec(`INSERT INTO calls (at, run, phase, branch, agent, session, tool,
		         kind, target, signature, repeat, on_target, seconds, ok, why, request,
		         adhoc)
		         VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			eventAt, e.s("run"), e.s("phase"), e.s("branch"), e.s("agent"),
			e.s("session"), e.s("tool"), kind, target, signature,
			repeat+1, onTarget+1, e.f("seconds"), ok, e.s("why"), e.s("request"),
			adhoc))
	case "spend":
		logExec(db.Exec(`UPDATE runs SET usd = coalesce(usd,0) + ? WHERE run=?`,
			e.f("usd"), e.s("run")))
	case "turn":
		logExec(db.Exec(`UPDATE runs SET turns = coalesce(turns,0) + 1 WHERE run=?`, e.s("run")))
	}
}

func stopSuperseded(name string, runs []string) {
	conf := loadConfig(env("AMMIT_CONFIG", "/config/limits.yml"))
	for _, old := range runs {
		ctx := map[string]string{"run": old, "name": name}
		for field, fieldValue := range contextOf(conf, old) {
			if ctx[field] == "" {
				ctx[field] = fieldValue
			}
		}
		log.Printf("ammit: superseded run %s of %s stopped: %s", shortRun(old), name, act("stop_run", conf, ctx))
	}
}
