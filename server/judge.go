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

// What is weighed, what is done about it, and how it is written down.

// judge writes down what was weighed and what came of it.
//
// A limit crossed silently is not a limit, and a kill nobody recorded is
// indistinguishable from a crash.
// A stuck thing is stuck on every tick. Without this, one hung request is a
// judgement every twenty seconds and a worker restarted three times a minute —
// which is how a watchdog turns into the outage. Once per cooldown, then again
// if it is still going.
var judged = map[string]float64{}

var judgedCount = map[string]int{}

// timesJudged is how often this rule has already been applied to this subject.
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

// Twice a limit is a different event from a limit.
//
// Crossing one is ordinary — an estimate was low, a phase was unlucky, and a
// warning is the right size of response. Crossing it twice over is not the same
// thing happening more: it is a claim that whatever the limit encoded is no
// longer true of this run, and it wants looking at rather than noting. A run
// that took 1600 turns needs a bigger number in the file; a run that took 3200
// needs somebody to read what it was doing.
//
// So a rule may name a second action for its own multiple, and the multiple is
// one setting for all of them.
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

// judgeBy is judge with the member whose hand it was (hands.go); nil is none.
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
	// WARN is called out, because a warning is the only judgement that changes
	// nothing: the run carries on, and if the line reads like every other line
	// nobody learns that a limit was crossed until they go looking. The turn
	// ceilings became warnings on 2026-09-19 and this is what makes them
	// audible.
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

// act runs the command the config names, with this run's details substituted.
//
// Commands rather than code: the watchdog does not need to know what kind of
// thing it is watching, only what to run when a number crosses a line.
// endsRun says whether an action leaves the run it was applied to alive.
//
// Restarting a worker does not "fix" a run — it destroys every run that worker
// was carrying, and the row here stays open as though nothing happened. Last
// night that meant one dead run was judged silent fourteen times over four
// hours, each judgement restarting a worker to save a run that the previous
// restart had already killed, until the four-hour timeout finally closed it.
//
// So an action that cannot leave a run running closes the run here, in the
// record, at the moment it is applied. What is listed is a decision, not a
// guess: a pipeline whose "restart" genuinely resumes work says so by leaving
// it out.
func endsRun(conf Config, action string) bool {
	for _, listed := range strings.Split(conf.str("actions", "ends_run",
		"stop_run,restart_worker"), ",") {
		if strings.TrimSpace(listed) == action && action != "" {
			return true
		}
	}
	return false
}

// judgeRunEnd says out loud that a run ended badly.
//
// Everything this service does was a hand and never a voice: it stops, retries,
// restarts and closes, and the person who wanted the run learns how it went by
// asking. On 16 September a run died on the environment gate at 13:50 and the
// next human word about it was a question at 14:22 - and the run before it had
// died to a rebuild that failed silently in CI. Two silences in one afternoon,
// both from systems that knew.
//
// So a verdict that is not green is an event with a hand on it, like any other
// judgement here: actions.on_run_verdict names what to do (notify by default),
// commands.notify says how. The reporting phase still writes the report; this
// is for the runs that never reach it.
func judgeRunEnd(run, name, verdict, summary string) {
	if run == "" || verdict == "" {
		return
	}
	switch strings.ToUpper(verdict) {
	case "GREEN", "OK", "PASS", "PASSED":
		return
	}
	conf := loadConfig(env("AMMIT_CONFIG", "/config/limits.yml"))
	action := conf.str("actions", "on_run_verdict", "notify")
	ctx := map[string]string{"run": run, "name": name, "verdict": verdict,
		"summary": summary}
	for field, fieldValue := range conf["context"] {
		ctx[field] = fieldValue
	}
	judge("run", run, name, "verdict."+strings.ToLower(verdict), 0, 0,
		action, act(action, conf, ctx))
}

// judgeEmptyRun records a run that finished having taken no turns.
//
// Read from the table rather than from the event: the client's run_end carries
// its own count of steps, and the count that matters is what actually arrived
// here. A run whose events never reached this service is exactly the case worth
// catching, and asking the client about it asks the wrong witness.
func judgeEmptyRun(run, verdict, summary string) {
	if run == "" {
		return
	}
	conf := loadConfig(env("AMMIT_CONFIG", "/config/limits.yml"))
	floor, ok := conf.num("limits", "turns_per_run_min")
	if !ok {
		floor = 1
	}
	if floor <= 0 {
		return
	}
	var turns float64
	var started, finished sql.NullFloat64
	mu.Lock()
	settleScan(db.QueryRow(`SELECT coalesce(turns,0), started, finished FROM runs WHERE run=?`,
		run).Scan(&turns, &started, &finished))
	mu.Unlock()
	if turns >= floor {
		return
	}
	action := conf.str("actions", "on_turns_min", "warn")
	ctx := map[string]string{"run": run, "verdict": verdict, "summary": summary}
	for field, fieldValue := range conf["context"] {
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
}

// stops says whether an action ends the run it is aimed at. warn does not, and
// neither does anything that only touches a session or a worker: the run goes
// on and the judgement stands beside it.
func stops(action string) bool {
	switch action {
	case "stop_run", "cancel_run", "close_run":
		return true
	}
	return false
}

// personCommands are a person's approval and nothing else's: approve_report
// posts a run's report to Jira and Teams. ammit never runs one as a limit's
// action, and /act runs one only for a hand that is not a run's agent
// (agentic-v-model services/orchestrator/approval_gate.go takes a request from
// ammit as the chat's approval). On 2026-10-12 a run of APF-3296 posted to
// Jira and Teams with nobody asked.
var personCommands = map[string]bool{"approve_report": true}

// byPerson is the context key only /act sets, after it has checked the caller.
const byPerson = "\x00by_person"

func act(name string, conf Config, ctx map[string]string) string {
	// A run of the host stand has no directory in the stack's runner, so
	// stop_run's docker exec reaches nothing there: run ee7f58c8 of APF-3122
	// (2026-10-27) answered every stop with "exit status 2" and went on. Its
	// stop is the host orchestrator's own POST /cancel (stop_run_host).
	if name == "stop_run" && conf.str("commands", "stop_run_host", "") != "" && hostRun(ctx["run"]) {
		name = "stop_run_host"
	}
	tmpl := conf.str("commands", name, "")
	if tmpl == "" {
		return "no command named " + name
	}
	if personCommands[name] && ctx[byPerson] != "yes" {
		return "refused: " + name + " is a person's approval - only a hand through /act " +
			"runs it, never a limit"
	}
	// A debug run on the subscription is a run the limits must watch and must
	// not touch. actions.enforce: off keeps every judgement and drops every
	// hand - nothing is stopped, retried or restarted until it is on again,
	// and the judgement says so. Starting a run and warning are not hands.
	if handsOff(conf) && name != "start_run" && name != "warn" {
		return "[hands off] " + name + " not run: actions.enforce is off"
	}
	// One cap on reviving, across every kind of retry. A retry that never
	// gives up is the same outage with more billing - 41 restarts in one
	// night on run 96dc986c. The (retry_max+1)th revival of a run is not a
	// revival, it is a run that will not come back: close it instead.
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
	// A hole nobody filled is not a command.
	//
	// The session-timeout branch set ctx["session"] and never ctx["agent"], so
	// retry_session went out asking the worker to retry a session literally
	// named "{agent}". It matched nothing — "retry session {agent} -> 0 wait(s)"
	// — ten times on APF-1934, and the record said the action had been applied.
	// A limit that fires and does nothing is worse than one that does not fire:
	// the row says it was handled.
	//
	// This was found and fixed once already, for requests; the comment saying so
	// sits forty lines above the branch where it survived. So the check belongs
	// here, once, rather than in each branch that has to remember.
	if hole := placeholder.FindString(tmpl); hole != "" {
		return "refused: " + hole + " was never filled — " + name +
			" would have been a no-op"
	}
	if dryRun {
		return "[dry run] " + tmpl
	}
	// A stop is the ticket's action until the run's row is finished: the run
	// is closing, and nothing resumes or fixes the ticket meanwhile. A stop
	// takes over whatever held it (actions.go).
	var stop int64
	if stops(name) || name == "stop_run_host" {
		owner := ctx[actionOwner]
		if owner == "" {
			owner = "ammit"
		}
		stop = openStop(ctx["run"], ctx["name"], owner)
	}
	output, err := exec.Command("sh", "-c", tmpl).CombinedOutput()
	if err != nil {
		stopNotSent(stop, err.Error())
	}
	reply := strings.TrimSpace(string(output))
	if len(reply) > 200 {
		// On a rune boundary: a cut through a Cyrillic letter left a broken
		// byte at the end of every Russian notice.
		cut := 200
		for cut > 0 && !utf8.RuneStart(reply[cut]) {
			cut--
		}
		reply = reply[:cut]
	}
	if err != nil {
		// What the command printed is why it failed. 2026-11-03:
		// watchdog_merge for agentic-v-model#1096 (chain 23884d89, cycle 1)
		// answered "failed: exit status 1" on a green, clean PR, and nothing
		// on record could say why it was not merged.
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

// When this process started. An age measured across our own absence is
// evidence about us, not about the run.
//
// The sleep guard in main.go covers a tick that arrives late; it cannot cover
// a restart, because a restart resets that clock to now. Run e3d2c550 died to
// exactly that: this service hung on one expensive query for nineteen minutes,
// took no heartbeats while it was down, and on coming back read a pulse aged
// 1163s against a limit of 120 - so its first act was to fire restart_worker
// at a run that had been alive and fine the whole time, breaking the stream
// and ending it.
//
// Nothing older than our own uptime is ours to judge.
// Wall clock, not monotonic, and that distinction is the whole of run
// 25e6a95b. The host slept for 407 seconds at 09:03; inside the Docker VM the
// monotonic clock sleeps with it, so time.Since read the round as on time and
// the suspend guard never fired - while the pulse, which is wall-clock
// timestamps the worker wrote, had jumped the full seven minutes. The guard
// against measuring our own absence was therefore blind to the one absence
// this machine actually has, and restart_worker went off at a run whose
// process had been asleep with everything else.
//
// Everything compared with an event timestamp has to be measured the way that
// timestamp was: by the clock that moves while the machine is suspended.
//
// Held as float bits in an atomic because it is moved from more than one
// goroutine: the judge loop on a late tick, and store() when a record waited
// so long for the writer that this process was deaf while it waited.
var _upSinceBits atomic.Uint64

func init() { _upSinceBits.Store(math.Float64bits(nowWall())) }

// upSince is the moment from which this process has been listening.
func upSince() float64 { return math.Float64frombits(_upSinceBits.Load()) }

// rearmAbsence moves upSince to now: everything older was silence this process
// could not have heard, so it is not silence it may judge.
func rearmAbsence() { _upSinceBits.Store(math.Float64bits(nowWall())) }

// _deafAfter is how long a record may wait for the writer before that wait
// counts as our absence: three ticks, the same lateness that marks a round as
// suspended. Set from AMMIT_TICK in main.
var _deafAfter atomic.Uint64

func init() { _deafAfter.Store(math.Float64bits(60)) }

func deafAfter() float64 { return math.Float64frombits(_deafAfter.Load()) }

// nowWall is the time every age here is measured in: seconds since the epoch,
// the same scale the events carry, and the clock that keeps counting while
// the VM is paused.
func nowWall() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func weigh(conf Config) {
	uptime := nowWall() - upSince()
	for _, openRun := range openRuns() {
		age := float64(time.Now().UnixNano())/1e9 - openRun.started
		// The fast pulse check, ahead of the slow work-silence one. The runner
		// posts a heartbeat every minute; timeouts.heartbeat (120s) is two
		// missed in a row, which is the process wedged or gone - reanimate it
		// with restart_worker, and act()'s retry_max cap turns the third dead
		// pulse into a close instead of a fourth restart. Skipped when there
		// is no heartbeat yet (-1): a pulse that never started is not a pulse
		// that stopped, and the worker_gone/orphan path below still catches
		// the run that died before its first beat.
		if heartbeat, ok := conf.num("timeouts", "heartbeat"); ok && heartbeat > 0 {
			// Only the silence measured AWAKE counts. The age of the pulse is
			// not the same question as how long we have watched it: a laptop
			// that sleeps for eighteen minutes wakes with every pulse aged
			// eighteen minutes, and none of that silence was witnessed.
			//
			// "pulse < up" used to say this and said it wrong. The two clocks
			// run at the same speed, so a pulse that starts older than our
			// uptime stays older than it forever: after a restart or a sleep
			// the check did not delay, it switched off, and the run that
			// really was dead was left to the slower paths below.
			//
			// The awake part of the silence is min(pulse, up). It is zero at
			// the moment we wake, so nothing is judged on a sleep; it reaches
			// timeouts.heartbeat one limit after waking if the pulse never
			// comes back, which is the reaper doing its job on evidence it
			// actually saw; and for a run alive across our absence it never
			// gets there, because the next beat lands within the minute.
			// The stillborn run: a row with a start and no pulse, ever.
			//
			// Skipping it here was deliberate - a pulse that never began is
			// not a pulse that stopped - and the corpse path below was meant
			// to catch it. It cannot: that path asks whether the WORKER
			// container is up, and the worker is a service container that is
			// always up, run or no run. So run e429dd53, killed thirteen
			// seconds in by a deploy that recreated the orchestrator under it,
			// stayed open for six hours; every start gate that asks ammit
			// whether a run is live was blocked by a run that had been dead
			// since one minute past one.
			//
			// A run that has not beaten once by timeouts.heartbeat after its
			// own start never got going. There is no session to retry and no
			// process to reanimate, so this closes the row rather than firing
			// a hand at it - the same treatment, and for the same reason, as
			// the corpse below. Measured awake, like everything else here.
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
					// A run on the host (run_start tags.where = local) has no
					// process in the runner container, so restarting that
					// container reanimates nothing of it - and kills whatever
					// the stack is running. 2026-10-12 00:28: APF-2327's host
					// run missed a beat, restart_worker hit
					// agentic-v-model-agent-runner-1, and APF-3296's stack run
					// ce792911 died two hours in.
					// A host run's pulse comes from the host runner. No hand of
					// ours reaches that process: restart_worker restarts the
					// stack's container and stop_run writes .cancel into it,
					// where the host run has no directory - "exit status 2",
					// judged 347 times on APF-3239 (runs 17486548, 473bf5aa)
					// while the row stayed open for hours over a runner whose
					// event loop had stopped turning. The pulse is gone and
					// nothing here can bring it back: close the row, say so,
					// and the watchdog resumes it once the host runner is up.
					if hostRun(openRun.run) {
						// Any event from the host runner is a pulse: its heartbeat
						// pauses through a network outage while it works on.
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
					// Past worker_gone the stop has had its chances. stop_run
					// writes .cancel for a runner that no longer holds the run
					// (a deploy recreated it, or it died) and nothing ever
					// writes run_end, so the row stayed open: WD-9c5e5b68-1
					// (run 7fa1edbb, 2026-10-26) sat "live" for over two hours
					// with its last heartbeat at 23:16, a gateway stop answered
					// "done" and changed nothing, and every start gate that asks
					// ammit whether a run is live refused APF-3301's restart.
					// The worker_gone check below never saw it: this branch
					// `continue`s first.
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
					for field, fieldValue := range conf["context"] {
						ctx[field] = fieldValue
					}
					judge("run", openRun.run, openRun.name, "timeouts.heartbeat", heartbeat, quiet,
						action, act(action, conf, ctx))
					continue
				}
			}
		}
		// A run whose worker has stopped reporting entirely is not a run to
		// act on - it is a corpse to close. The worker heartbeats every minute
		// while it is alive, so a run this quiet has no process behind it: a
		// stack restart, a kill -9, a hard stop. Judging its orphaned spans
		// bought two hours of no-op retries on one ghost, and the blind
		// stop_run it finally earned touched .cancel into the directory the
		// ticket's NEXT run was using. No commands for the dead: close the
		// row, say why, move on. Zero disables, like every limit here.
		if gone, ok := conf.num("timeouts", "worker_gone"); ok && gone > 0 && age > gone {
			// A different ear from the turn-silence one, on purpose. The
			// turn judgement listens for AGENTS (an agentless row must not
			// blind its aim); this one asks whether the worker PROCESS is
			// alive at all, and for that any event the worker itself sent
			// counts - a service_log line, an item boundary, a heartbeat.
			// Feeding it the agented-only pulse turned a behave module's
			// forty legal silent minutes into a corpse: run c306ccfe was
			// closed as "worker gone" four minutes after its own control
			// chatter, mid-suite, mid-frame. Only ammit's own instruments
			// (samples, probes) stay excluded - they prove ammit is alive,
			// not the worker.
			if quiet := heardFrom(openRun.run); quiet > gone {
				// Ask the docker daemon before signing the certificate. Run
				// 46a57530 sat in a real fifteen-minute wedge - a session
				// resume hung with no event of any kind - and came back to
				// life four seconds after this closed its row. A container
				// the daemon calls running is a wedge, not a corpse: leave
				// the row open so the wedge stays judged (the turn timeout
				// aims and retries it); close only what is genuinely not
				// there any more.
				// A recreated worker under a live run - the orphan case -
				// is caught earlier and faster by the heartbeat check at the
				// top of this loop: the fresh empty container sends no
				// heartbeat for the run, so on_heartbeat_gone fires at 120s
				// and closes it within a few restarts, long before this. What
				// is left here is the genuine wedge: a running container that
				// IS still heartbeating but whose work has gone quiet past
				// worker_gone. Leave it - the turn timeout aims and retries,
				// and retry_max ends that if it never wakes.
				if workerUp(conf) {
					continue
				}
				finish(openRun.run, "BLOCKED", fmt.Sprintf(
					"ammit: worker gone - nothing heard for %.0fs", quiet))
				continue
			}
		}
		ctx := map[string]string{"run": openRun.run, "name": openRun.name,
			// Which fan-out branch the run was last heard from, so a command can
			// name one branch instead of taking the whole run down with it.
			"branch": lastBranch(openRun.run)}
		// What shape of run this is, so the two limits that bound a whole run can
		// be given a per-mode value. Empty for a run that never said, and an
		// empty scope keeps every unscoped number exactly as it was.
		mode := runMode(openRun.run)
		for field, fieldValue := range conf["context"] {
			ctx[field] = fieldValue
		}

		// The ticket's budget, over its whole chain of runs (chainStart). Past
		// it the run is closed and the watchdog records it without a cycle:
		// more time is a person's decision, not a fix. Scoped by mode like
		// timeouts.run: a regression is the whole suite, hours past a
		// ticket's four (timeouts.ticket.regression).
		if limit, ok := conf.numFor("timeouts", "ticket", mode); ok && limit > 0 && !strings.HasPrefix(openRun.name, "WD-") {
			_, began := chainStart(openRun.run, openRun.started)
			root, spent := chainSpent(openRun.run, openRun.started)
			// timeouts.ticket_since: chains that began before the limit was
			// switched on finish under the terms they started with.
			since, _ := conf.num("timeouts", "ticket_since")
			if began >= since && spent > limit {
				// The row is not the run. Closing it alone left the process
				// working on: run f69603e4 of APF-3122 (2026-10-27) was closed
				// over budget and its host step went on, and the stand answered
				// the next start with "already running". stop_run reaches it.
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
			// Same rule as the money cap below: the action decides.
			if stops(action) {
				finish(openRun.run, "BLOCKED",
					fmt.Sprintf("ammit: over timeouts.run (%.0fs)", limit))
				continue
			}
		}
		// Money as it arrives, not only as it is billed. The SDK's bill comes
		// at session end and never for a session this service stops; the turns
		// come as they happen and the catalog prices them. The larger of the
		// two is the run's spend: the bill where it has come, the count where
		// it has not. Judged on the bill alone, eighteen stopped sessions of
		// run f4a30b19 cost nothing.
		if limit, ok := conf.numFor("limits", "usd_per_run", mode); ok {
			if usd := spentUSD(openRun); usd > limit {
				action := conf.str("actions", "on_usd", "stop_run")
				judge("run", openRun.run, openRun.name, "limits.usd_per_run", limit, usd, action,
					act(action, conf, ctx))
				// The close belongs to the action, not to the limit.
				//
				// It was unconditional, so actions.on_usd: warn was a setting
				// that did nothing: run a50736ce was judged "warn" at $70.07
				// and closed BLOCKED in the same breath, one phase short of
				// its report, with the configuration saying it should have
				// been told and left alone. A limit says what is true; the
				// action says what to do about it, and a config that cannot
				// choose is not a config.
				if stops(action) {
					finish(openRun.run, "BLOCKED", "ammit: over limits.usd_per_run")
					continue
				}
			}
		}
		// What the pipeline is carrying, turn after turn.
		//
		// One number, not two. An average per session is this number multiplied
		// by the turns the session took and divided by them again — a third
		// figure derived from two that are already here, arriving only once the
		// session is over, which is after every turn in it has been paid for.
		//
		// A cost limit says a run spent too much and a turn limit says it took
		// too many; neither says the prompt was three times the size it needed
		// to be, which is the cheapest thing to fix and the easiest to not
		// notice. One run carried a 253 KB document in every message: 27 million
		// tokens re-sent, a quarter of the run, invisible in both the dollars and
		// the turns because it looked exactly like ordinary work.
		//
		// Measured per session as the context each of its turns carried, which is
		// what a prompt costs when it is sent again and again.
		// One turn, as it was sent. The per-session average below says a session
		// was heavy after it has finished; this says a turn is heavy while the
		// next one has not been paid for yet.
		if limit, ok := conf.num("limits", "turn_tokens"); ok && limit > 0 {
			if size, who, phase := heaviestTurn(openRun.run); size > limit &&
				!recently("limits.turn_tokens", openRun.run+who, 900) {
				action := conf.str("actions", "on_turn_tokens", "warn")
				ctx["agent"], ctx["phase"] = who, phase
				judge("turn", openRun.run, who, "limits.turn_tokens", limit, size,
					action, act(action, conf, ctx))
			}
		}
		// One session's turns. The run-wide count above cannot see this: a fan-out
		// of twenty-three branches made 1336 turns between them and every session
		// stayed under its own ceiling while the run stayed under its own, so
		// nothing anywhere had an opinion about the middle.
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
		// The spinner the turn count cannot see: requests piling up, no tool
		// touched. on_session_turns went back to warn because restarting on
		// the count restarted the sessions that needed the turns; this reads
		// the signal that change was actually aimed at. Absent or zero window
		// switches it off, like every limit whose zero is a decision.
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
				// The full session key as {agent}, same addressing as the
				// session timeout above: the worker's control handle accepts
				// agent@branch and ends exactly this branch's session.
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
		// The wait the model never saw: the CLI retrying its own requests
		// with back-off, on 429 and 529, and saying so in api_retry system
		// messages. Run 16922dd7 spent most of a twenty-minute fan-out there
		// and was read as a slow model, then as an API ceiling; a probe put
		// the ceiling at twenty times what the run got. Seconds per session
		// inside limits.spin_window; the answer is warn, because a throttled
		// account is a fact to record and nobody to kill.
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
			// The same run, judged silent again and again, is one fault reported
			// many times. Fourteen judgements in one night, each restarting a
			// worker that could not resume the run it had killed, and the run's
			// row stayed open through all of it — so the cooldown grew to the
			// gap between them and nothing changed. Twice, then leave it: if the
			// action was going to work it worked, and if it was not, repeating it
			// is only more damage.
			if quiet, agent, phase := quietFor(openRun.run); quiet > limit &&
				!testRunning(conf, openRun.run) &&
				timesJudged("timeouts.turn", openRun.run) < 2 &&
				!recently("timeouts.turn", openRun.run, limit) {
				// When a whole run goes quiet, the last thing that spoke is the
				// thing that stopped speaking — so this can be aimed at that one
				// session rather than at the container around it. Restarting the
				// container was the old answer, and it treats one wedged agent by
				// killing every branch beside it and the run they belong to.
				action := conf.str("actions", "on_turn_timeout", "warn")
				ctx["agent"], ctx["phase"] = agent, phase
				if agent == "" {
					// Nothing to aim at: whatever spoke last did not name an
					// agent. Then, and only then, the blunt instrument.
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
		// One request to the model, timed from out here. Inside the run this is
		// invisible: a call that never comes back has no error to log and no
		// retry to trigger, and the two-hour silence that cost a run its
		// afternoon looked exactly like a long think.
		if limit, ok := conf.num("timeouts", "request"); ok {
			// Two limits, because a wait is two different things wearing one
			// name. Between "asked the model" and "the model answered" nothing
			// observed here has ever taken three minutes. But the same gap also
			// covers a tool the agent asked for, and one of those tools runs a
			// browser through a suite for twenty minutes — cut that at the
			// model's limit and the watchdog is breaking the work it guards.
			//
			// Which one this is comes from what the session said last: a tool
			// call is logged before the wait it causes.
			tool, hasTool := conf.num("timeouts", "request_tool")
			for request, age := range openSpans(openRun.run, "request_start", "request_end", "session") {
				// A wait inside a session that has already ended is not a wait.
				//
				// Events are sent best-effort — a pipeline must not stop because
				// its bookkeeping is down — so a server that blinks loses some,
				// and the one whose loss matters is the one that closes a span.
				// It stays open for ever after, and this service dutifully asks
				// for a restart of a session that finished an hour ago. Twice
				// tonight, on a run that had no long wait at all: the longest was
				// 98 seconds.
				//
				// The record already answers it. A session says when it ended,
				// under the same agent and branch the wait was opened with.
				if spanIsOrphaned(openRun.run, request) {
					continue
				}
				rule, against := "timeouts.request", limit
				if hasTool && afterTool(openRun.run, request) {
					rule, against = "timeouts.request_tool", tool
					// A wait dressed as a tool call gets the turn's limit, not
					// the browser suite's hour (progress.go, waitingCall) -
					// unless a test is running, which is what the wait may
					// be for, and a test has limits of its own.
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
				// Who to aim at, not just what is late. Without this the command
				// went out with "{agent}" in it, unsubstituted, and asked the
				// worker to retry a session by that literal name — which matched
				// nothing, so a real hang would have been answered with a no-op.
				who, wbr, _ := spanFacts(openRun.run, request)
				// The full session key, not the bare agent: fourteen branches
				// each run an agent called "implement", and a bare name asks
				// the worker to end every one of them for one branch's hang.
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
		// A test and a test module are different sizes of the same thing, and a
		// pipeline that cannot bound them separately ends up bounding neither:
		// one scenario stuck on a locator looks nothing like a whole .feature
		// grinding through forty of them, and the number that catches the first
		// would cut the second in half.
		//
		// What a "module" is belongs to the stack, not to this service: a
		// .feature here, a test file elsewhere, a class somewhere else. The
		// client says what kind of thing it started and the limit is looked up
		// under that name, so timeouts.test and timeouts.module are simply the
		// two kinds that most stacks have.
		for spanItem, age := range openSpans(openRun.run, "item_start", "item_end", "session") {
			kind, agent := itemFacts(openRun.run, spanItem)
			if kind == "" || reserved[kind] {
				continue
			}
			against, ok := conf.num("timeouts", kind)
			// The client's own deadline for this item, when it sent one and it
			// is the larger: the judgement is against the number the item is
			// actually killed at, not a limit set for the typical item.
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
		// One number for every phase is one number for phases that are not
		// alike. Planning ran 4 to 20 minutes across six runs and then took
		// 37 on the seventh, well inside a 90-minute ceiling that was set for
		// the implement phase and says nothing about this one. A limit that
		// no realistic failure can reach is not a limit.
		//
		// So `timeouts.phase_<name>` overrides `timeouts.phase` for that
		// phase, and the judgement says which one it was measured against.
		if base, ok := conf.num("timeouts", "phase"); ok {
			for phaseKey, age := range openPhases(openRun.run) {
				phase, branch := splitPhaseKey(phaseKey)
				limit, named := base, "timeouts.phase"
				if own, has := conf.num("timeouts", "phase_"+phase); has && own > 0 {
					limit, named = own, "timeouts.phase_"+phase
				}
				if age > limit && !recently(named, phaseKey, limit) {
					// actions.on_phase_timeout_<name> overrides the general
					// action: a phase whose overrun means the run is lost
					// (funcreqs at twenty minutes) ends the run, not the phase.
					action := conf.str("actions", "on_phase_timeout_"+phase,
						conf.str("actions", "on_phase_timeout", "warn"))
					// The command's {phase} is the key: a branch's phase is
					// stopped as phase@branch, so the sibling branches still
					// in that phase are not stopped with it.
					ctx["phase"] = phaseKey
					ctx["branch"] = branch
					judge("phase", openRun.run, phaseKey, named, limit, age, action,
						act(action, conf, ctx))
				}
			}
		}
		// A repair loop past its cap, counted from the run's own phase_start
		// events: loops.laps_<phase>. laps.go says why it is not left to the
		// runner.
		judgeRepairLaps(openRun.run, conf, ctx)
		// The silence limit below cannot see a session that never stops
		// talking: a funcreq branch made fifty turns in twenty minutes on
		// run 16922dd7 and was quiet for no more than four minutes at a
		// stretch. `timeouts.session_age_<agent>` is measured against the
		// session's AGE, from session_start, for that agent's sessions only;
		// actions.on_session_age_<agent> answers it, stop_run by default,
		// because a session that old has lost the run, not the branch.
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
		// The other edge of a phase. Every ceiling above says when a phase
		// has taken too long; nothing said when it took too little, and an
		// agent phase that closes in seconds is the louder fault: the agent
		// answered without doing the work, and the next phase starts on
		// nothing. timeouts.phase_min is a floor for phases that ran a
		// session; actions.on_phase_min answers it, stop_run by default.
		// The floor is per phase, because the phases are not alike.
		//
		// One number for every phase, because what it judges is not the
		// clock. A phase that answered without doing the work took no turn;
		// a repair that mended one line in nineteen seconds took one. Reading
		// only the seconds needed a floor per kind of phase, and that grew a
		// general value plus three exceptions written as a YAML anchor this
		// service could not read - dead the day they were written, which is
		// how run 558879e7 was ended by a floor nobody had chosen for it.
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
				// Judged by silence, not by age. An implement session did two
				// and a half hours of honest engineering - a thousand model
				// round-trips, tool calls every couple of minutes - and this
				// judgement, then keyed to age, shot at it three times; killing
				// a working session restarts a thousand requests from zero. A
				// session that is TALKING is alive however old it is; a session
				// that has gone silent for the limit is gone, however young.
				quiet := sessionQuiet(openRun.run, session)
				if quiet < 0 {
					quiet = age
				}
				if quiet > limit && !recently("timeouts.session", session, limit) {
					action := conf.str("actions", "on_session_timeout", "warn")
					// A session is keyed agent@branch by the client. The whole
					// key goes out as {agent}: the worker's control handle
					// accepts it and ends exactly this branch's session, where
					// the bare agent name would end every branch running an
					// agent by that name. {branch} still carries the tail for
					// commands that address a branch.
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

// sweepCrashed closes the rows of runs whose process was taken out from under
// them while this service was not there to see it. Once per process life,
// after one grace of listening.
//
// A host that dies takes the worker and this watchdog down in the same second.
// Nobody writes run_end, so the row stays open, and every gate that asks "is a
// run live" answers yes about a run that ended hours ago. On 14 September
// APF-1934 sat behind exactly that: the daemon went down at 19:06, and the row
// was still blocking starts at 22:16, when a person closed it by hand.
//
// The discriminator is the run's own voice after we came back, never its age
// against some start time. It used to be "every event predates the worker
// container's start", and that is not death: this service restarting kills no
// runner, a host run has no process in that container at all, and a docker
// runner that survived the restart is alive whatever the container's clock
// says. On 2026-11-04 at 15:20:37 a deploy recreated ammit and the stack's
// worker within seconds of each other; APF-3478's host run 2d1357cb, working
// in envrules, was "last heard 5s before the worker started", closed BLOCKED,
// and its runner stopped when it saw its row closed.
//
// So: listen for timeouts.heartbeat (two of the runner's minute beats) after
// we came back, measured awake (upSince moves on a suspend). A run that said
// anything in that time is alive and none of this function's business; a run
// that stayed silent through two beats has no process behind it, and its row
// is closed. A run born after we came back is weigh's to judge (stillborn).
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

// shellSafe is a value as it may enter a command template. The templates
// wrap their holes in single quotes - '{payload}', 'echo "{summary}"' - and a
// value carrying one of its own closes that quote and runs whatever follows:
// a run's summary is an agent's prose, and prose has apostrophes. The
// typographic one reads the same and quotes nothing.
func shellSafe(value string) string {
	return strings.ReplaceAll(value, "'", "’")
}

// fillHoles puts each value into its {key} of tmpl, in one pass over the
// template as written. A hole that sits between double quotes - notify is
// sh -c 'echo "... {summary}"' - is read by a shell that runs backticks and $(
// there and ends the quote on a ", so those go in as look-alikes too. Run
// 196b3eb5's summary quoted `bash /engine/tools/run_suite.sh` and
// `coverage_gate.py`, and ammit ran both in its own container ("sh: bash: not
// found"). A hole outside double quotes, like start_run's '{payload}' JSON,
// keeps its " as they are. A hole with no value stays for the hole check.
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

// withContext is what a command template is filled from: the caller's values,
// and limits.yml's context block for every hole the caller did not name.
//
// Each caller used to copy the context in itself, and two forgot. The watchdog
// asked commands.watchdog_merge for PR #631 (chain 0effa7ec, cycle 2) with
// only {pr}, {run} and {name}; the template is `docker exec {worker} gh pr
// merge ...`, the hole check refused it - "{worker} was never filled —
// watchdog_merge would have been a no-op" - and a green, clean PR sat
// unmerged until the cycle failed as "still not merged". watchdog_deploy had
// the same gap. The hole check sits in act() and command() once, so the
// context does too. A value the caller names wins, so the existing callers
// mean exactly what they did.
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

// whereOf is the stand a run_start payload names: tags.where as the host
// runner writes it, or tags.resolved.where / tags.params.where as the
// orchestrator's snapshot of the run's parameters writes it (orchestrator
// #777). Read only as tags.where, APF-3239's host run of 2026-10-23 counted
// as a stack run and held the docker stand's deploy and its next run.
func whereOf(payload string) string {
	return `coalesce(` + payload + `->'tags'->>'where', ` + payload +
		`->'tags'->'resolved'->>'where', ` + payload + `->'tags'->'params'->>'where')`
}

// hostRun is a run that does not run in the runner container: its run_start
// says a `where` that a stand in stands.yml sends.
func hostRun(run string) bool {
	mu.Lock()
	defer mu.Unlock()
	var where string
	settleScan(db.QueryRow(`SELECT coalesce(max(`+whereOf("payload")+`), '') FROM events
	               WHERE run = ? AND kind = 'run_start'`, run).Scan(&where))
	if where == "" {
		return false
	}
	for _, candidate := range loadStands() {
		if candidate.Where == where {
			return true
		}
	}
	return false
}
