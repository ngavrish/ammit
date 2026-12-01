package main

import (
	"encoding/json"
	"log"
	"time"
)

// What an event becomes when it lands.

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
	// A record that waited this long for the writer is time this process
	// could not take anything: every producer's POST waited with it, and the
	// gateway queued the rest of that run's records behind the one it was
	// still trying to deliver. Run 6d42457b's heartbeats from 433s to 791s
	// arrived only after ~800s, and the pulse read in between was our own
	// deafness. Silence nobody could hear is not silence to judge.
	if waited := nowWall() - asked; waited > deafAfter() {
		log.Printf("ammit: a %s record waited %.0fs for the writer; "+
			"re-arming the absence clock", e.s("kind"), waited)
		rearmAbsence()
	}
	// Once more here rather than only at the door: sweeps and samples make
	// events of their own, and "if a field is not on RECORD.md it is not
	// stored" has to be true of this service's own events too, or the page is
	// a rule for other people.
	e, _ = recordOf(e)
	// jsonb refuses a NUL inside a string, and so does every text column.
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
	indexEvent(id, eventAt, e)
	// A run this store has never heard of gets a row on its first event.
	//
	// The start event travels the same wire as everything else, and that wire
	// blinks: a DNS hiccup at the wrong second dropped one, and a run with no row
	// is a run no limit applies to — invisible to the cost cap, to the deadline,
	// to the queue's idea of what is running. The row is what makes a run real
	// here, so any event may create it and run_start merely fills in the name.
	if run := e.s("run"); run != "" && e.s("kind") != "run_start" {
		logExec(db.Exec(`INSERT INTO runs (run, name, started) VALUES (?,?,?)
		         ON CONFLICT DO NOTHING`,
			run, run, eventAt))
	}

	switch e.s("kind") {
	case "run_start":
		// Tie the queue row to the run it turned into.
		//
		// The queue starts an item and the run is minted afterwards, elsewhere,
		// so the row never learned which run it had become — and run_end closes a
		// queue row by run id, which matched nothing. Four rows sat at "running"
		// with no run against them, and with queue.parallel at one that is a
		// queue that will never start anything again. It had been refusing for
		// three days, twenty-six times over.
		//
		// The oldest running row for this ticket that has not been tied to
		// anything: a queue is a line, and the one at the front is the one that
		// just started.
		logExec(db.Exec(`UPDATE queue SET run = ? WHERE id = (
		           SELECT id FROM queue WHERE name = ? AND state = 'running'
		             AND coalesce(run,'') = '' ORDER BY id LIMIT 1)`,
			e.s("run"), e.s("name")))
		// The resume that row was queued under has done its job: the ticket
		// is a live run now, which every reader sees (ticket_actions).
		closeResumesStarted(e.s("run"), eventAt)
		// A new run of a ticket supersedes any older run still open under the
		// same name. The two share one directory (/runs/<name>), and stop_run
		// is addressed by name: on 28 August a worker restart orphaned a run
		// mid-flight, its open spans aged in this watchdog for two hours, and
		// the blind stop_run they finally earned touched .cancel into the
		// directory the ticket's NEXT run was nine minutes into using — a dead
		// run's verdict killed the live one. A run that was still open when
		// its ticket started over was not going to finish; say so and close it.
		// Closing the row did not stop the process: run bb5b761b of APF-3499
		// (2026-11-16), superseded 45 s after it began, worked on in the
		// stack's runner for four hours until timeouts.run cancelled it, and
		// fcd2628f went on on the host after a resume took its place - two
		// runs of one ticket on one machine. A stop names its run in .cancel
		// now, and every run has its own directory, so the stop the comment
		// above feared reaches only the run it names.
		var superseded []string
		if openRows, err := db.Query(`SELECT run FROM runs WHERE name=? AND run<>? AND finished IS NULL`,
			e.s("name"), e.s("run")); err == nil {
			for openRows.Next() {
				var old string
				if openRows.Scan(&old) == nil {
					superseded = append(superseded, old)
				}
			}
			_ = openRows.Err() // a cut-off read stops fewer runs, never the wrong one
			closeRows(openRows)
		}
		logExec(db.Exec(`UPDATE runs SET finished=?, verdict='BLOCKED',
		         summary='superseded: a newer run of this ticket started'
		         WHERE name=? AND run<>? AND finished IS NULL`,
			eventAt, e.s("name"), e.s("run")))
		if len(superseded) > 0 {
			go stopSuperseded(e.s("name"), superseded)
		}
		// An upsert of the two fields this event knows, not a REPLACE of the
		// row: any event may create a run's row and the money and the turns
		// start piling into it at once, so a run_start that put the row back
		// with its defaults erased whatever had already landed. A client sends
		// off the caller's thread, which makes the order a race nobody
		// controls, and the fixture in this repository lost it about half the
		// time - the same run reported $0.50 and $0.40 on two identical builds.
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
		// A run that ended having done nothing.
		//
		// Every rule here is about overshoot — too many turns, too long, too
		// much money — and a run that dies a minute in breaks none of them. It
		// spends nothing. It is, on every number this service watches, an
		// exemplary run. One ended on a NameError ninety seconds after it
		// started, wrote its verdict, and nothing anywhere said a word; it was
		// noticed eleven minutes later by somebody watching a turn counter that
		// was never going to move.
		//
		// Undershoot is the other half of the same job. A run is here to do
		// work, and one that finished without taking a turn did not.
		// In a goroutine, because store() holds mu with a defer and both
		// judgeEmptyRun and judge() take it themselves. Called inline, the first
		// run_end after this shipped locked the watchdog and every event behind
		// it: /runs stopped answering, the deploy refused rather than guess, and
		// nothing was judged again until the container was restarted. A mutex in
		// Go is not reentrant and this file locks in a dozen places — anything
		// called from inside store() must take the lock for itself, later.
		go judgeEmptyRun(e.s("run"), e.s("verdict"), e.s("summary"))
		// And say so, for the runs that die before the phase that reports.
		go judgeRunEnd(e.s("run"), e.s("name"), e.s("verdict"), e.s("summary"))
	case "gate":
		// The round is counted here rather than trusted from the caller: a
		// pipeline knows what it found, and this service knows how many times it
		// has been told.
		var round int
		settleScan(db.QueryRow(`SELECT count(*) FROM gates WHERE run=? AND phase=? AND
		             coalesce(branch,'')=?`, e.s("run"), e.s("phase"),
			e.s("branch")).Scan(&round))
		logExec(db.Exec(`INSERT INTO gates (at, run, phase, branch, verdict, findings,
		         round, seconds) VALUES (?,?,?,?,?,?,?,?)`,
			eventAt, e.s("run"), e.s("phase"), e.s("branch"), e.s("verdict"),
			int(e.f("findings")), round+1, e.f("seconds")))
	case "call":
		// The counts are worked out here rather than trusted from the caller:
		// the client knows what it just did, this service knows how often it has
		// been told, and only one of those is a count.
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

// stopSuperseded stops the processes of runs a newer run of their ticket
// replaced, each by its own run id (stop_run, or the host's stopper for a run
// of the host stand - act decides).
func stopSuperseded(name string, runs []string) {
	conf := loadConfig(env("AMMIT_CONFIG", "/config/limits.yml"))
	for _, old := range runs {
		ctx := map[string]string{"run": old, "name": name}
		for field, fieldValue := range conf["context"] {
			if ctx[field] == "" {
				ctx[field] = fieldValue
			}
		}
		log.Printf("ammit: superseded run %s of %s stopped: %s", shortRun(old), name, act("stop_run", conf, ctx))
	}
}
