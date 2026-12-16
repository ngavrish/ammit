package main

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

var judged = map[string]float64{}

var judgedCount = map[string]int{}

func timesJudged(rule, subject string) int {
	return judgedCount[rule+"\x1f"+subject]
}

func recently(rule, subject string, cooldown float64) bool {
	if cooldown < 60 {
		cooldown = 60
	}
	now := float64(time.Now().UnixNano()) / 1e9
	cooldownKey := rule + "\x1f" + subject
	if last, ok := judged[cooldownKey]; ok && now-last < cooldown {
		return true
	}
	judged[cooldownKey] = now
	judgedCount[cooldownKey]++
	return false
}

func escalated(conf Config, rule string, threshold, observed float64,
	action string) (string, bool) {
	factor, ok := conf.num("escalate", "factor")
	if !ok || factor <= 1 || threshold <= 0 || observed < threshold*factor {
		return action, false
	}
	escalation := "on_" + strings.TrimPrefix(strings.TrimPrefix(rule, "limits."), "timeouts.")
	if over := conf.str("actions", escalation+"_over", ""); over != "" {
		return over, true
	}
	return conf.str("actions", "on_escalation", action), true
}

func judge(scope, run, subject, rule string, threshold, observed float64,
	action, outcome string) {
	judgeBy(nil, scope, run, subject, rule, threshold, observed, action, outcome)
}

func judgeBy(who *handWho, scope, run, subject, rule string, threshold, observed float64,
	action, outcome string) {
	var member, name, via any
	if who != nil {
		member, name, via = who.email, who.name, who.via
		if name == "" {
			name = nil
		}
	}
	mu.Lock()
	logExec(db.Exec(`INSERT INTO judgements (at, run, scope, subject, rule, threshold,
	         observed, action, outcome, member, member_name, via) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		float64(time.Now().UnixNano())/1e9, run, scope, subject, rule, threshold,
		observed, action, outcome, member, name, via))
	mu.Unlock()

	mark := "ammit"
	if action == "warn" {
		mark = "ammit WARN"
	}
	byWho := ""
	if who != nil {
		byWho = " (by " + who.String() + ")"
	}
	log.Printf("%s: %s — %.0f against %.0f on %s %s -> %s %s%s",
		mark, rule, observed, threshold, orDash(run), subject, action, outcome, byWho)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func endsRun(conf Config, action string) bool {
	for _, listed := range strings.Split(conf.str("actions", "ends_run",
		"stop_run,restart_worker"), ",") {
		if strings.TrimSpace(listed) == action && action != "" {
			return true
		}
	}
	return false
}

func judgeRunEnd(run, name, verdict, summary string) error {
	if run == "" || verdict == "" {
		return skipped("no run or no verdict to judge")
	}
	switch strings.ToUpper(verdict) {
	case "GREEN", "OK", "PASS", "PASSED":
		return skipped("a green verdict has nothing to judge")
	}
	conf := loadConfig(env("AMMIT_CONFIG", "/config/limits.yml"))
	action := conf.str("actions", "on_run_verdict", "notify")
	ctx := map[string]string{"run": run, "name": name, "verdict": verdict,
		"summary": summary}
	for field, fieldValue := range contextOf(conf, run) {
		ctx[field] = fieldValue
	}
	judge("run", run, name, "verdict."+strings.ToLower(verdict), 0, 0,
		action, act(action, conf, ctx))
	return nil
}

func judgeEmptyRun(run, verdict, summary string) error {
	if run == "" {
		return skipped("no run to judge")
	}
	conf := loadConfig(env("AMMIT_CONFIG", "/config/limits.yml"))
	floor, ok := conf.num("limits", "turns_per_run_min")
	if !ok {
		floor = 1
	}
	if floor <= 0 {
		return skipped("the empty-run floor is off")
	}
	var turns float64
	var started, finished sql.NullFloat64
	mu.Lock()
	settleScan(db.QueryRow(`SELECT coalesce(turns,0), started, finished FROM runs WHERE run=?`,
		run).Scan(&turns, &started, &finished))
	mu.Unlock()
	if turns >= floor {
		return skipped("the run did enough turns")
	}
	action := conf.str("actions", "on_turns_min", "warn")
	ctx := map[string]string{"run": run, "verdict": verdict, "summary": summary}
	for field, fieldValue := range contextOf(conf, run) {
		ctx[field] = fieldValue
	}
	lived := 0.0
	if started.Valid && finished.Valid {
		lived = finished.Float64 - started.Float64
	}
	judge("run", run, strings.TrimSpace(verdict+" "+summary), "limits.turns_per_run_min",
		floor, turns, action, act(action, conf, ctx))
	log.Printf("ammit: run %s finished after %.0fs having taken %.0f turns: %s",
		run, lived, turns, summary)
	return nil
}

func stops(action string) bool {
	switch action {
	case "stop_run", "cancel_run", "close_run":
		return true
	}
	return false
}

func recordStop(conf Config, ctx map[string]string) string {
	if handsOff(conf) {
		return "[hands off] stop_run not recorded: actions.enforce is off"
	}
	if dryRun {
		return "[dry run] stop of " + ctx["run"] + " recorded"
	}
	owner := ctx[actionOwner]
	if owner == "" {
		owner = "ammit"
	}
	recorded := "stop recorded"
	if openStop(ctx["run"], ctx["name"], owner) == 0 {
		recorded = "no stop recorded: the run is unknown, already finished, or already being stopped"
	}
	command := "stop_run_now"
	if hostRun(ctx["run"]) {
		command = "stop_run_host"
	}
	return recorded + "; the runner was asked now: " + act(command, conf, ctx)
}

var defaultCommands = map[string]string{
	"stop_run_now": `curl -sfS -m 10 -X POST {control} -H "Content-Type: application/json" ` +
		`-d '{"scope":"run","id":"{name}","run":"{name}","run_id":"{run}","action":"stop"}'`,
}

var personCommands = map[string]bool{"approve_report": true}

const byPerson = "\x00by_person"

func act(name string, conf Config, ctx map[string]string) string {

	if stops(name) {
		return recordStop(conf, ctx)
	}
	tmpl := conf.str("commands", name, defaultCommands[name])
	if tmpl == "" {
		return "no command named " + name
	}
	if personCommands[name] && ctx[byPerson] != "yes" {
		return "refused: " + name + " is a person's approval - only a hand through /act " +
			"runs it, never a limit"
	}

	if handsOff(conf) && name != "start_run" && name != "warn" {
		return "[hands off] " + name + " not run: actions.enforce is off"
	}

	if name == "retry_session" || name == "retry_branch" ||
		name == "retry_phase" || name == "restart_worker" {
		run := ctx["run"]
		if run == "" {
			run = ctx["name"]
		}
		if run != "" {
			if max, ok := conf.num("limits", "retry_max"); ok && max > 0 {
				reanimations[run]++
				if float64(reanimations[run]) > max {
					finish(run, "BLOCKED", fmt.Sprintf(
						"revived %d times and still not reporting - past "+
							"limits.retry_max (%.0f); closed rather than "+
							"revived again", reanimations[run]-1, max))
					return fmt.Sprintf("closed: retry_max %.0f reached", max)
				}
			}
		}
	}
	tmpl = fillHoles(tmpl, withContext(conf, ctx))

	if hole := placeholder.FindString(tmpl); hole != "" {
		return "refused: " + hole + " was never filled — " + name +
			" would have been a no-op"
	}
	if dryRun {
		return "[dry run] " + tmpl
	}

	output, err := exec.Command("sh", "-c", tmpl).CombinedOutput()
	reply := strings.TrimSpace(string(output))
	if len(reply) > 200 {

		cut := 200
		for cut > 0 && !utf8.RuneStart(reply[cut]) {
			cut--
		}
		reply = reply[:cut]
	}
	if err != nil {

		if reply == "" {
			return fmt.Sprintf("failed: %v", err)
		}
		return fmt.Sprintf("failed: %v: %s", err, reply)
	}
	if reply == "" {
		return "done"
	}
	return reply
}

func finish(run, verdict, summary string) {
	mu.Lock()
	now := float64(time.Now().UnixNano()) / 1e9
	logExec(db.Exec(`UPDATE runs SET finished=?, verdict=?, summary=? WHERE run=?`,
		now, verdict, summary, run))
	logExec(db.Exec(`UPDATE queue SET state='done', finished=? WHERE run=?`, now, run))
	closeStopsOf(run, now)
	mu.Unlock()
	closeSpansOf(run, now, "the run ended")
}

var _upSinceBits atomic.Uint64

func init() { _upSinceBits.Store(math.Float64bits(nowWall())) }

func upSince() float64 { return math.Float64frombits(_upSinceBits.Load()) }

func rearmAbsence() { _upSinceBits.Store(math.Float64bits(nowWall())) }

var _deafAfter atomic.Uint64

func init() { _deafAfter.Store(math.Float64bits(60)) }

func deafAfter() float64 { return math.Float64frombits(_deafAfter.Load()) }

func nowWall() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func weigh(conf Config) {
	uptime := nowWall() - upSince()
	for _, openRun := range openRuns() {
		age := float64(time.Now().UnixNano())/1e9 - openRun.started

		if heartbeat, ok := conf.num("timeouts", "heartbeat"); ok && heartbeat > 0 {

			if pulse := heartbeatAge(openRun.run); pulse < 0 {
				born := age
				if uptime < born {
					born = uptime
				}
				if born > heartbeat {
					finish(openRun.run, "BLOCKED", fmt.Sprintf(
						"ammit: stillborn - no heartbeat in the %.0fs since "+
							"the run started, so nothing ever got going", born))
					log.Printf("ammit: closed stillborn run %s (%s) - no "+
						"heartbeat in %.0fs", openRun.run, openRun.name, born)
					continue
				}
			}
			if pulse := heartbeatAge(openRun.run); pulse >= 0 {
				quiet := pulse
				if uptime < quiet {
					quiet = uptime
				}
				if quiet > heartbeat {
					action := conf.str("actions", "on_heartbeat_gone", "stop_run")

					if hostRun(openRun.run) {

						if eventAge := runnerEventAge(openRun.run); eventAge >= 0 && eventAge <= heartbeat {
							continue
						}
						judge("run", openRun.run, openRun.name, "timeouts.heartbeat", heartbeat, quiet,
							"close", "a host run: no hand reaches its runner, the row is closed")
						finish(openRun.run, "BLOCKED", fmt.Sprintf(
							"ammit: the host runner stopped beating %.0fs ago - its process "+
								"is wedged or gone; restart the host stand and resume", quiet))
						continue
					}

					if gone, ok := conf.num("timeouts", "worker_gone"); ok && gone > 0 && quiet > gone {
						judge("run", openRun.run, openRun.name, "timeouts.heartbeat", heartbeat, quiet,
							"close", "no heartbeat past worker_gone; the stop reached nothing")
						finish(openRun.run, "BLOCKED", fmt.Sprintf(
							"ammit: no heartbeat for %.0fs, past worker_gone (%.0fs) - "+
								"nothing holds this run any more", quiet, gone))
						continue
					}
					ctx := map[string]string{"run": openRun.run, "name": openRun.name,
						"branch": lastBranch(openRun.run)}
					for field, fieldValue := range contextOf(conf, openRun.run) {
						ctx[field] = fieldValue
					}
					judge("run", openRun.run, openRun.name, "timeouts.heartbeat", heartbeat, quiet,
						action, act(action, conf, ctx))
					continue
				}
			}
		}

		if gone, ok := conf.num("timeouts", "worker_gone"); ok && gone > 0 && age > gone {

			if quiet := heardFrom(openRun.run); quiet > gone {

				if hostRun(openRun.run) {
					judge("run", openRun.run, openRun.name, "timeouts.worker_gone", gone, quiet,
						"close", "a host run: the pulse beats but no work event came; the row is closed")
					finish(openRun.run, "BLOCKED", fmt.Sprintf(
						"ammit: the host runner beats but did no work for %.0fs - "+
							"the run is hung; restart the host stand and resume", quiet))
					continue
				}
				if workerUp(conf) {
					continue
				}
				finish(openRun.run, "BLOCKED", fmt.Sprintf(
					"ammit: worker gone - nothing heard for %.0fs", quiet))
				continue
			}
		}
		ctx := map[string]string{"run": openRun.run, "name": openRun.name,

			"branch": lastBranch(openRun.run)}

		mode := runMode(openRun.run)
		for field, fieldValue := range contextOf(conf, openRun.run) {
			ctx[field] = fieldValue
		}

		if limit, ok := conf.numFor("timeouts", "ticket", mode); ok && limit > 0 && !strings.HasPrefix(openRun.name, "WD-") {
			_, began := chainStart(openRun.run, openRun.started)
			root, spent := chainSpent(openRun.run, openRun.started)

			since, _ := conf.num("timeouts", "ticket_since")
			if began >= since && spent > limit {

				judge("run", openRun.run, openRun.name, TicketBudgetRule, limit, spent, "stop_run",
					"the ticket's chain is over its budget: "+act("stop_run", conf, ctx))
				finish(openRun.run, "BLOCKED", fmt.Sprintf(
					"ammit: %s is over its ticket budget - %.1fh worked by its chain of runs from run %s, "+
						"against timeouts.ticket = %.1fh. More time is a person's decision",
					openRun.name, spent/3600, shortRun(root), limit/3600))
				continue
			}
		}
		if limit, ok := conf.numFor("timeouts", "run", mode); ok && age > limit {
			action := conf.str("actions", "on_run_timeout", "stop_run")
			judge("run", openRun.run, openRun.name, "timeouts.run", limit, age, action,
				act(action, conf, ctx))

			if stops(action) {
				finish(openRun.run, "BLOCKED",
					fmt.Sprintf("ammit: over timeouts.run (%.0fs)", limit))
				continue
			}
		}

		if limit, ok := conf.numFor("limits", "usd_per_run", mode); ok {
			if usd := spentUSD(openRun); usd > limit {
				action := conf.str("actions", "on_usd", "stop_run")
				judge("run", openRun.run, openRun.name, "limits.usd_per_run", limit, usd, action,
					act(action, conf, ctx))

				if stops(action) {
					finish(openRun.run, "BLOCKED", "ammit: over limits.usd_per_run")
					continue
				}
			}
		}

		if limit, ok := conf.num("limits", "turn_tokens"); ok && limit > 0 {
			if size, who, phase := heaviestTurn(openRun.run); size > limit &&
				!recently("limits.turn_tokens", openRun.run+who, 900) {
				action := conf.str("actions", "on_turn_tokens", "warn")
				ctx["agent"], ctx["phase"] = who, phase
				judge("turn", openRun.run, who, "limits.turn_tokens", limit, size,
					action, act(action, conf, ctx))
			}
		}

		if limit, ok := conf.num("limits", "turns_per_session"); ok && limit > 0 {
			for who, turns := range turnsPerSession(openRun.run) {
				if turns <= limit || recently("limits.turns_per_session", openRun.run+who, 900) {
					continue
				}
				action := conf.str("actions", "on_session_turns", "warn")
				ctx["agent"] = who
				judge("session", openRun.run, who, "limits.turns_per_session", limit, turns,
					action, act(action, conf, ctx))
				if endsRun(conf, action) {
					finish(openRun.run, "BLOCKED", fmt.Sprintf(
						"ammit: %s took %.0f turns in one session", who, turns))
					break
				}
			}
		}

		if window, ok := conf.num("limits", "spin_window"); ok && window > 0 {
			minreq, ok := conf.num("limits", "spin_requests")
			if !ok || minreq <= 0 {
				minreq = 30
			}
			for session, reqs := range spinningSessions(openRun.run, window, minreq) {
				if recently("limits.session_spin", openRun.run+session, window) {
					continue
				}
				action := conf.str("actions", "on_session_spin", "retry_session")

				ctx["session"] = session
				ctx["agent"], ctx["branch"] = session, ""
				if atSign := strings.Index(session, "@"); atSign >= 0 {
					ctx["branch"] = session[atSign+1:]
				}
				judge("session", openRun.run, session, "limits.session_spin", minreq,
					reqs, action, act(action, conf, ctx))
				if endsRun(conf, action) {
					finish(openRun.run, "BLOCKED", fmt.Sprintf(
						"ammit: %s made %.0f requests in %.0fs without touching "+
							"a tool", session, reqs, window))
					break
				}
			}
		}

		if limit, ok := conf.num("limits", "retry_wait"); ok && limit > 0 {
			window, _ := conf.num("limits", "spin_window")
			if window <= 0 {
				window = 600
			}
			for session, secs := range retryWaits(openRun.run, window) {
				if secs <= limit || recently("limits.retry_wait", openRun.run+session, window) {
					continue
				}
				action := conf.str("actions", "on_retry_wait", "warn")
				ctx["session"] = session
				ctx["agent"], ctx["branch"] = session, ""
				if atSign := strings.Index(session, "@"); atSign >= 0 {
					ctx["branch"] = session[atSign+1:]
				}
				judge("session", openRun.run, session, "limits.retry_wait", limit, secs,
					action, act(action, conf, ctx))
			}
		}
		if limit, ok := conf.num("limits", "turns_per_run"); ok && float64(openRun.turns) > limit {
			action := conf.str("actions", "on_turns", "warn")
			action, over := escalated(conf, "limits.turns_per_run", limit,
				float64(openRun.turns), action)
			if !recently("limits.turns_per_run", openRun.run+action, 1800) {
				rule := "limits.turns_per_run"
				if over {
					rule += " (twice over)"
				}
				judge("run", openRun.run, openRun.name, rule, limit, float64(openRun.turns),
					action, act(action, conf, ctx))
			}
		}

		if limit, ok := conf.num("timeouts", "turn"); ok {

			if quiet, agent, phase := quietFor(openRun.run); quiet > limit &&
				!testRunning(conf, openRun.run) &&
				timesJudged("timeouts.turn", openRun.run) < 2 &&
				!recently("timeouts.turn", openRun.run, limit) {

				action := conf.str("actions", "on_turn_timeout", "warn")
				ctx["agent"], ctx["phase"] = agent, phase
				if agent == "" {

					action = conf.str("actions", "on_turn_timeout_blind", "stop_run")
				}
				judge("turn", openRun.run, strings.TrimSpace(agent+" "+phase), "timeouts.turn",
					limit, quiet, action, act(action, conf, ctx))
				if endsRun(conf, action) {
					finish(openRun.run, "BLOCKED", fmt.Sprintf(
						"ammit: silent for %.0fs, and %s ends the run", quiet, action))
					continue
				}
			}
		}

		if limit, ok := conf.num("timeouts", "request"); ok {

			tool, hasTool := conf.num("timeouts", "request_tool")
			for request, age := range openSpans(openRun.run, "request_start", "request_end", "session") {

				if spanIsOrphaned(openRun.run, request) {
					continue
				}
				rule, against := "timeouts.request", limit
				if hasTool && afterTool(openRun.run, request) {
					rule, against = "timeouts.request_tool", tool

					if wait, ok := conf.num("timeouts", "wait"); ok && wait > 0 && !testRunning(conf, openRun.run) {
						if waiting, _ := waitingCall(openRun.run, request); waiting {
							rule, against = "timeouts.wait", wait
						}
					}
				}
				if against <= 0 || age <= against || recently(rule, request, against) {
					continue
				}
				limit = against
				action := conf.str("actions", "on_request_timeout", "stop_run")

				who, wbr, _ := spanFacts(openRun.run, request)

				if wbr != "" {
					who = who + "@" + wbr
				}
				ctx["request"], ctx["agent"] = request, who
				judge("request", openRun.run, request, rule, against, age,
					action, act(action, conf, ctx))
				if endsRun(conf, action) {
					finish(openRun.run, "BLOCKED", fmt.Sprintf(
						"ammit: a request ran %.0fs, and %s ends the run", age, action))
					break
				}
			}
		}

		for spanItem, age := range openSpans(openRun.run, "item_start", "item_end", "session") {
			kind, agent := itemFacts(openRun.run, spanItem)
			if kind == "" || reserved[kind] {
				continue
			}
			against, ok := conf.num("timeouts", kind)

			if budget := itemBudget(openRun.run, spanItem); budget > against {
				against, ok = budget, true
			}
			if !ok || against <= 0 || age <= against || recently("timeouts."+kind, spanItem, against) {
				continue
			}
			action := conf.str("actions", "on_"+kind+"_timeout",
				conf.str("actions", "on_item_timeout", "warn"))
			ctx["item"], ctx["kind"] = spanItem, kind
			if agent != "" {
				ctx["agent"] = agent
			}
			judge(kind, openRun.run, spanItem, "timeouts."+kind, against, age, action,
				act(action, conf, ctx))
		}

		if base, ok := conf.num("timeouts", "phase"); ok {
			livePhases, unread := openPhases(openRun.run)
			if unread != nil && !recently("timeouts.phase.unread", openRun.run, base) {
				judge("phase", openRun.run, "-", "timeouts.phase", base, 0, "warn",
					"limit not checked: the run's open phases could not be read: "+unread.Error())
			}
			for phaseKey, age := range livePhases {
				phase, branch := splitPhaseKey(phaseKey)
				limit, named := base, "timeouts.phase"
				if own, has := conf.num("timeouts", "phase_"+phase); has && own > 0 {
					limit, named = own, "timeouts.phase_"+phase
				}
				if age > limit && !recently(named, phaseKey, limit) {

					action := conf.str("actions", "on_phase_timeout_"+phase,
						conf.str("actions", "on_phase_timeout", "warn"))

					ctx["phase"] = phaseKey
					ctx["branch"] = branch
					judge("phase", openRun.run, phaseKey, named, limit, age, action,
						act(action, conf, ctx))
				}
			}
		}

		if judgeStages(openRun.run, conf, ctx) {
			continue
		}

		noteSkip("judgeRepairLaps", judgeRepairLaps(openRun.run, conf, ctx))

		for session, age := range openSpans(openRun.run, "session_start", "session_end", "session") {
			agent := session
			if atSign := strings.Index(session, "@"); atSign >= 0 {
				agent = session[:atSign]
			}
			limit, has := conf.num("timeouts", "session_age_"+agent)
			if !has || limit <= 0 || age <= limit || recently("timeouts.session_age_"+agent, session, limit) {
				continue
			}
			action := conf.str("actions", "on_session_age_"+agent, "stop_run")
			ctx["session"] = session
			ctx["agent"], ctx["branch"] = session, ""
			if atSign := strings.Index(session, "@"); atSign >= 0 {
				ctx["branch"] = session[atSign+1:]
			}
			judge("session", openRun.run, session, "timeouts.session_age_"+agent, limit, age,
				action, act(action, conf, ctx))
		}

		if floor, ok := conf.num("timeouts", "phase_min"); ok && floor > 0 {
			for phase, secs := range shortPhases(openRun.run, floor) {
				if recently("timeouts.phase_min", openRun.run+phase, 86400) {
					continue
				}
				action := conf.str("actions", "on_phase_min", "stop_run")
				ctx["phase"] = phase
				judge("phase", openRun.run, phase, "timeouts.phase_min", floor, secs,
					action, act(action, conf, ctx))
				if endsRun(conf, action) {
					finish(openRun.run, "BLOCKED", fmt.Sprintf(
						"ammit: phase %s ran its agents, took no turn, and "+
							"closed in %.0fs - under the %.0fs floor",
						phase, secs, floor))
					break
				}
			}
		}
		if limit, ok := conf.num("timeouts", "session"); ok {
			for session, age := range openSpans(openRun.run, "session_start", "session_end", "session") {

				quiet := sessionQuiet(openRun.run, session)
				if quiet < 0 {
					quiet = age
				}
				if quiet > limit && !recently("timeouts.session", session, limit) {
					action := conf.str("actions", "on_session_timeout", "warn")

					ctx["session"] = session
					ctx["agent"], ctx["branch"] = session, ""
					if atSign := strings.Index(session, "@"); atSign >= 0 {
						ctx["branch"] = session[atSign+1:]
					}
					judge("session", openRun.run, session, "timeouts.session", limit, quiet,
						action, act(action, conf, ctx))
				}
			}
		}
	}
}

func sweepCrashed(conf Config) bool {
	grace := 120.0
	if heartbeat, ok := conf.num("timeouts", "heartbeat"); ok && heartbeat > 0 {
		grace = heartbeat
	}
	since := upSince()
	if nowWall()-since < grace {
		return false
	}
	for _, openRun := range openRuns() {
		if openRun.started >= since {
			continue
		}
		heardAt, ok := lastHeard(openRun.run)
		if ok && heardAt >= since {
			continue
		}
		quiet := nowWall() - since
		finish(openRun.run, "BLOCKED", fmt.Sprintf(
			"ammit: crash sweep - nothing heard in the %.0fs since ammit came back "+
				"(%.0fs grace, two heartbeats), so the process behind this row is gone",
			quiet, grace))
		log.Printf("ammit: crash sweep closed run %s (%s) - silent for %.0fs "+
			"since ammit came back", openRun.run, openRun.name, quiet)
	}
	return true
}

func shellSafe(value string) string {
	return strings.ReplaceAll(value, "'", "’")
}

func fillHoles(tmpl string, values map[string]string) string {
	var b strings.Builder
	quoted := false
	for pos := 0; pos < len(tmpl); {
		if tmpl[pos] == '{' {
			if end := strings.IndexByte(tmpl[pos:], '}'); end > 0 {
				if filled, ok := values[tmpl[pos+1:pos+end]]; ok {
					if quoted {
						b.WriteString(dquoteSafe.Replace(shellSafe(filled)))
					} else {
						b.WriteString(shellSafe(filled))
					}
					pos += end + 1
					continue
				}
			}
		}
		if tmpl[pos] == '"' {
			quoted = !quoted
		}
		b.WriteByte(tmpl[pos])
		pos++
	}
	return b.String()
}

var dquoteSafe = strings.NewReplacer("`", "’", "\"", "”", "$", "＄", "\\", "∖")

func withContext(conf Config, ctx map[string]string) map[string]string {
	all := make(map[string]string, len(ctx)+len(conf["context"]))
	for field, fieldValue := range conf["context"] {
		all[field] = fieldValue
	}
	for field, fieldValue := range ctx {
		all[field] = fieldValue
	}
	return all
}

func whereOf(payload string) string {
	return `coalesce(` + payload + `->'tags'->>'where', ` + payload +
		`->'tags'->'resolved'->>'where', ` + payload + `->'tags'->'params'->>'where')`
}

func hostRun(run string) bool {
	mu.Lock()
	defer mu.Unlock()
	var runTag string
	settleScan(db.QueryRow(`SELECT coalesce(max(`+whereOf("payload")+`), '') FROM events
	               WHERE run = ? AND kind = 'run_start'`, run).Scan(&runTag))
	if runTag == "" {
		return false
	}
	for _, candidate := range loadStands() {
		if candidate.Tag == runTag {
			return true
		}
	}
	return false
}
