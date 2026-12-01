package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

// What a run's spans say: what is open, what is quiet, what is stuck.

// closeSpansOf writes the closing events for everything still open under a run
// that is over.
//
// A run does not end tidily. It is stopped from outside, or its worker is
// restarted under it, and whatever was in flight at that moment — a request, a
// session, a phase, a deploy — never sends the event that would close it. Left
// alone those spans read as still running, for ever: the charts draw them
// growing, and anything asking "what is open" gets an answer about a run that
// finished last night. Two of them have been sitting in this database since a
// three-second restart yesterday.
//
// A span cannot outlive its run. So the run's end is their end, recorded as
// what it is — closed because the run ended, not because the work finished —
// and never mistaken for a clean one: ok is false and the reason says who did
// it.
// notClosed drops the spans ammit closed on a run's behalf, unless asked for.
// They carry an age where a duration belongs and it is measured in hours.
func notClosed(r *http.Request) string {
	if r.URL.Query().Get("closed") != "" {
		return ""
	}
	return " AND coalesce((payload->>'error'),'') NOT ILIKE 'closed by ammit%'"
}

func closeSpansOf(run string, at float64, why string) {
	pairs := []struct{ start, end, column string }{
		{"request_start", "request_end", "session"},
		{"item_start", "item_end", "session"},
		// Keyed on the session, not on the agent: a fan-out runs seven
		// branches of one agent at once, and under the agent's name they are a
		// single span opening seven times. The client sends agent@branch.
		{"session_start", "session_end", "session"},
		{"phase_start", "phase_end", "phase"},
	}
	for _, pair := range pairs {
		for span, age := range openSpans(run, pair.start, pair.end, pair.column) {
			closeEvent := event{"kind": pair.end, "at": at, "run": run, pair.column: span,
				"ok": false, "seconds": age,
				"error": "closed by ammit: " + why}
			if pair.column != "session" {
				closeEvent["session"] = span
			}
			store(closeEvent)
		}
	}
}

type openRun struct {
	run, name    string
	started, usd float64
	turns        int
}

func openRuns() []openRun {
	mu.Lock()
	defer mu.Unlock()
	runRows, err := db.Query(`SELECT run, coalesce(name,''), started, coalesce(usd,0),
	                       coalesce(turns,0) FROM runs
	                       WHERE finished IS NULL AND started > ?`,
		float64(time.Now().Add(-72*time.Hour).UnixNano())/1e9)
	if err != nil {
		return nil
	}
	defer func() { logClose(runRows.Close()) }()
	var out []openRun
	for runRows.Next() {
		var r openRun
		if err := runRows.Scan(&r.run, &r.name, &r.started, &r.usd, &r.turns); err == nil {
			out = append(out, r)
		}
	}
	_ = runRows.Err() // a cut-off read is the shorter answer it always was
	return out
}

// quietFor is how long a run has said nothing.
//
// The client reports a turn per exchange, so silence inside a live run is a turn
// that has not come back — which is the failure this whole service was written
// for, and the one nothing inside the pipeline could see.
// lastBranch is the branch of the newest event of this run, or "" if this run
// never fanned out.
func lastBranch(run string) string {
	mu.Lock()
	defer mu.Unlock()
	var branch string
	settleScan(db.QueryRow(`SELECT coalesce(branch,'') FROM events WHERE run=? AND coalesce(branch,'') <> ''
	             ORDER BY id DESC LIMIT 1`, run).Scan(&branch))
	return branch
}

// runMode is the flow a run is executing, from the tag its opening event
// carried. Empty when the run never said — an older run, or a pipeline that
// does not tag — and an empty scope is what makes every limit fall back to its
// unscoped value, so a run that cannot say which shape it is keeps the numbers
// it has always been judged by.
//
// Read from run_start first and note second: the runner opens a run it did not
// start with a note carrying the same tags, and both are the same fact.
func runMode(run string) string {
	mu.Lock()
	defer mu.Unlock()
	var mode string
	settleScan(db.QueryRow(`SELECT coalesce((payload->'tags'->>'mode'),'') FROM events
	             WHERE run=? AND kind IN ('run_start','note')
	               AND coalesce((payload->'tags'->>'mode'),'') <> ''
	             ORDER BY id ASC LIMIT 1`, run).Scan(&mode))
	return mode
}

// afterTool says whether this wait is one the agent caused by asking for a
// tool. The session logs the tool call, then waits for it to finish, so the
// newest thing said by this session before the wait began settles it.
func afterTool(run, request string) bool {
	mu.Lock()
	defer mu.Unlock()
	var started float64
	var agent, wait string
	if err := db.QueryRow(`SELECT at, coalesce(agent,''),
	                       coalesce((payload->>'wait'),'')
	                       FROM events
	                       WHERE run=? AND kind='request_start' AND session=?
	                       ORDER BY id DESC LIMIT 1`, run, request).
		Scan(&started, &agent, &wait); err != nil {
		return false
	}
	// The runner says what the wait covers, when it says anything: "tool"
	// spans a tool's execution and gets the browser-suite hour, "model" means
	// the tools are settled and only the answer is outstanding - which has no
	// business taking ten minutes. The log-level guess below misread exactly
	// that case: the runner logs a tool's RESULT at level tool too, so a hung
	// model stream right after a delivered result sat under the hour ceiling
	// for thirteen minutes on run 0337ed5e.
	if wait == "tool" || wait == "model" {
		return wait == "tool"
	}
	var level string
	if err := db.QueryRow(`SELECT coalesce((payload->>'level'),'')
	                       FROM events WHERE run=? AND kind='log' AND agent=? AND at<=?
	                       ORDER BY id DESC LIMIT 1`, run, agent, started).
		Scan(&level); err != nil {
		return false
	}
	return level == "tool"
}

// spanFacts is who opened this wait, on which branch, and when.
func spanFacts(run, request string) (string, string, float64) {
	mu.Lock()
	defer mu.Unlock()
	var at float64
	var agent, branch string
	settleScan(db.QueryRow(`SELECT at, coalesce(agent,''), coalesce(branch,'')
	             FROM events WHERE run=? AND kind='request_start' AND session=?
	             ORDER BY id DESC LIMIT 1`, run, request).Scan(&at, &agent, &branch))
	return agent, branch, at
}

// spanIsOrphaned says whether this request belongs to a session that has since
// ended — which makes it a lost event rather than a hanging call.
func spanIsOrphaned(run, request string) bool {
	agent, branch, startedAt := spanFacts(run, request)
	if agent == "" {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	var ended int
	settleScan(db.QueryRow(`SELECT count(*) FROM events WHERE run=? AND kind='session_end'
	             AND coalesce(agent,'')=? AND coalesce(branch,'')=? AND at>=?`,
		run, agent, branch, startedAt).Scan(&ended))
	return ended > 0
}

// itemFacts is what an open unit of work said about itself when it started:
// what kind of thing it is, and who is running it.
func itemFacts(run, item string) (string, string) {
	mu.Lock()
	defer mu.Unlock()
	var kind, agent string
	// itemkind, not kind: `kind` on an event is already the event's own name, so
	// what sort of unit this is has to travel under a name of its own.
	settleScan(db.QueryRow(`SELECT coalesce((payload->>'itemkind'),''), coalesce(agent,'')
	             FROM events WHERE run=? AND kind='item_start' AND session=?
	             ORDER BY id DESC LIMIT 1`, run, item).Scan(&kind, &agent))
	return kind, agent
}

// itemBudget is the deadline the client said it would kill this item at, in
// seconds, or 0 when it said none. A suite runner that grows a feature's
// deadline with the scenarios selected (forty-six at forty seconds is not one
// module's twenty minutes) sends it as `budget` on item_start; judged against
// timeouts.module alone, the run warned and retried a feature that was inside
// the deadline it was actually given.
func itemBudget(run, item string) float64 {
	mu.Lock()
	defer mu.Unlock()
	var budget float64
	settleScan(db.QueryRow(`SELECT coalesce(jnum(payload->'budget'), 0)
	             FROM events WHERE run=? AND kind='item_start' AND session=?
	             ORDER BY id DESC LIMIT 1`, run, item).Scan(&budget))
	return budget
}

// turnsPerSession is how many turns each agent has taken in the session it has
// open now — not across the run, which is a different question with a different
// answer when an agent runs once per branch.
func turnsPerSession(run string) map[string]float64 {
	mu.Lock()
	defer mu.Unlock()
	// One session is one agent on one branch, and only while it is open.
	// Keyed on the agent alone this summed every funcreq branch of a
	// fan-out into one number (314 "turns in one session" on run 6843c553)
	// and went on warning about it every fifteen minutes for an hour after
	// the last of those sessions had ended.
	turnRows, err := db.Query(`
		SELECT coalesce(t.agent,'') || CASE WHEN coalesce(t.branch,'')<>'' THEN '@'||t.branch ELSE '' END,
		       count(*) FROM events t
		WHERE t.run=? AND t.kind='turn' AND coalesce(t.agent,'') <> ''
		  AND t.at >= coalesce((SELECT max(s.at) FROM events s
		      WHERE s.run=t.run AND s.kind='session_start'
		        AND coalesce(s.agent,'')=coalesce(t.agent,'')
		        AND coalesce(s.branch,'')=coalesce(t.branch,'')), 0)
		  AND NOT EXISTS (SELECT 1 FROM events e WHERE e.run=t.run AND e.kind='session_end'
		        AND coalesce(e.agent,'')=coalesce(t.agent,'')
		        AND coalesce(e.branch,'')=coalesce(t.branch,'')
		        AND e.at >= coalesce((SELECT max(s2.at) FROM events s2
		            WHERE s2.run=t.run AND s2.kind='session_start'
		              AND coalesce(s2.agent,'')=coalesce(t.agent,'')
		              AND coalesce(s2.branch,'')=coalesce(t.branch,'')), 0))
		GROUP BY 1`, run)
	if err != nil {
		return nil
	}
	defer func() { logClose(turnRows.Close()) }()
	turns := map[string]float64{}
	for turnRows.Next() {
		var who string
		var n float64
		if err := turnRows.Scan(&who, &n); err == nil {
			turns[who] = n
		}
	}
	_ = turnRows.Err() // a cut-off read is the shorter answer it always was
	return turns
}

// spinningSessions is every open session that keeps asking the model and has
// not touched a tool for a whole window: at least minRequests request_starts
// in the trailing window seconds and zero tool calls in the same window.
//
// This is the shape a turn count cannot see. The session that motivated it
// made ninety-seven requests in ten minutes, seventy-two returning nothing,
// with no tool call and no error anywhere — formally nothing was wrong, so no
// watchdog reacted, and the phase waited on it while thirteen sibling branches
// had finished. The two signals together are what tells it from honest work:
// a session composing one long answer makes a handful of requests, and a
// session grinding through a suite makes calls — measured across a whole
// four-hour run, no healthy session ever crossed both lines at once.
//
// What counts as a request is the model ANSWERING, not a frame arriving. The
// runner records one request per message out of the CLI's stream, and that
// stream carries bookkeeping: on run ab93afec, 13,899 of 15,100 recorded
// requests were SystemMessage/thinking_tokens counters, 0.02s apart, against
// 746 assistant messages. Counting frames, a planner that spent ten minutes
// thinking read as 218 requests with no tool call - "spinning" - and earned a
// retry_session that ended a session doing exactly what it was asked to do.
// Twice in one run, and in the two runs before it.
//
// So the count is AssistantMessage request_ends: one per answer the model
// actually produced. The pathology this was written for - ninety-seven
// requests, seventy-two returning nothing - is ninety-seven answers and still
// crosses the line; a session thinking hard between two tool calls no longer
// does.
//
// Returns session key -> requests in the window.
func spinningSessions(run string, window, minRequests float64) map[string]float64 {
	mu.Lock()
	defer mu.Unlock()
	since := float64(time.Now().UnixNano())/1e9 - window
	sessionRows, err := db.Query(`
		SELECT s.session,
		  (SELECT count(*) FROM events r WHERE r.run=s.run AND r.kind='request_end'
		     AND coalesce(r.agent,'')=s.agent AND coalesce(r.branch,'')=s.branch
		     AND r.at>=?
		     AND (r.payload->>'msg')='AssistantMessage') reqs,
		  (SELECT count(*) FROM events c WHERE c.run=s.run AND c.kind='call'
		     AND coalesce(c.session,'')=s.session AND c.at>=?) calls
		FROM (SELECT max(run) run, coalesce(session,'') session,
		             max(coalesce(agent,'')) agent, max(coalesce(branch,'')) branch
		      FROM events WHERE run=? AND kind='session_start'
		        AND coalesce(session,'')<>''
		        AND coalesce(session,'') NOT IN (
		            SELECT coalesce(session,'') FROM events
		            WHERE run=? AND kind='session_end')
		      GROUP BY 2) s`, since, since, run, run)
	if err != nil {
		return nil
	}
	defer func() { logClose(sessionRows.Close()) }()
	spinning := map[string]float64{}
	for sessionRows.Next() {
		var session string
		var reqs, calls float64
		if err := sessionRows.Scan(&session, &reqs, &calls); err == nil &&
			calls == 0 && reqs >= minRequests {
			spinning[session] = reqs
		}
	}
	_ = sessionRows.Err() // a cut-off read is the shorter answer it always was
	return spinning
}

// heaviestTurn is the largest single prompt this run has sent recently, and who
// sent it. Recently rather than ever, because a run is judged on what it is
// doing now: one heavy turn an hour ago is history, and a limit that keeps
// firing on history cannot be acted on.
func heaviestTurn(run string) (float64, string, string) {
	mu.Lock()
	defer mu.Unlock()
	since := float64(time.Now().Add(-15*time.Minute).UnixNano()) / 1e9
	var size float64
	var who, phase string
	settleScan(db.QueryRow(`SELECT coalesce(jnum(payload->'context'), 0),
	                    coalesce(agent,'?'), coalesce(phase,'')
	             FROM events WHERE run=? AND kind='turn' AND at>=?
	             ORDER BY coalesce(jnum(payload->'context'), 0) DESC
	             LIMIT 1`, run, since).Scan(&size, &who, &phase))
	return size, who, phase
}

// workerUp asks the docker daemon whether the worker container is running.
// Best effort with a short leash: a daemon that cannot answer in five seconds
// is treated as "unknown", and unknown keeps the certificate unsigned - the
// caller then leaves the row open, which is the recoverable mistake.
func workerUp(conf Config) bool {
	running, ok := inspectWorker(conf, "{{.State.Running}}")
	if !ok {
		return true // unknown: do not certify a death the daemon cannot confirm
	}
	return running == "true"
}

// inspectWorker asks the daemon one field about the worker container. The only
// place this service shells out to docker for an answer (act() shells out to
// give orders, which is a different thing): both questions we ask - is it
// running, when did it start - are the same call with a different format, and
// one call site is one place to put the leash, the empty-name check and the
// meaning of silence.
//
// ok is false when the daemon cannot say, and every caller must read that as
// "unknown", never as "no".
func inspectWorker(conf Config, format string) (string, bool) {
	worker := conf.str("context", "worker", "")
	if worker == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inspected, err := exec.CommandContext(ctx, "docker", "inspect", "-f",
		format, worker).Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(inspected)), true
}

// heardFrom is seconds since the WORKER said anything at all - any event it
// sent, agented or not; only the watchdog's own instruments are excluded.
func heardFrom(run string) float64 {
	mu.Lock()
	defer mu.Unlock()
	var at float64
	// heartbeat excluded alongside the watchdog's own instruments: it is the
	// process pulse, and a 60-second pulse would otherwise reset this
	// work-silence measure forever, hiding a wedged session behind a living
	// loop. Work-silence and process-pulse are two questions with two checks.
	err := db.QueryRow(`SELECT at FROM events
	                    WHERE run=? AND kind NOT IN ('sample','netprobe','heartbeat')
	                    ORDER BY id DESC LIMIT 1`, run).Scan(&at)
	if err != nil {
		return 0
	}
	return float64(time.Now().UnixNano())/1e9 - at
}

// heartbeatAge is seconds since the runner PROCESS last said it is looping,
// or -1 when it has never sent a heartbeat (an old run, or one that died
// before the first pulse - do not judge a pulse that never started). This is
// the fast reaper run 14 lacked: the worker was recreated and no work event
// came, but nothing watched the pulse because the pulse was not an event.
func heartbeatAge(run string) float64 {
	mu.Lock()
	defer mu.Unlock()
	var at float64
	err := db.QueryRow(`SELECT at FROM events
	                    WHERE run=? AND kind='heartbeat'
	                    ORDER BY id DESC LIMIT 1`, run).Scan(&at)
	if err != nil {
		return -1
	}
	return float64(time.Now().UnixNano())/1e9 - at
}

// runnerEventAge is how long ago the run's runner last sent anything at all.
// A host runner that sees the network drop probes it (netprobe) and keeps
// working, but its heartbeat pauses with the outage; APF-3239 (run
// 298dfc86) was closed as "stopped beating" at 10:56 while its bugsrules
// phase ended at 10:56:13. Any event is the runner's own word that it lives.
func runnerEventAge(run string) float64 {
	mu.Lock()
	defer mu.Unlock()
	var at float64
	// Not the watchdog's own instruments: samples, probes, progress lines and
	// service logs keep arriving for a run nobody runs any more, and counted
	// as the runner's word they kept WD-9c5e5b68-1 open eighty minutes after
	// its last heartbeat, holding the docker deploy behind a corpse
	// (2026-10-27).
	err := db.QueryRow(`SELECT at FROM events WHERE run=?
	                    AND kind NOT IN ('sample','netprobe','progress','service_log')
	                    ORDER BY id DESC LIMIT 1`, run).Scan(&at)
	if err != nil {
		return -1
	}
	return float64(time.Now().UnixNano())/1e9 - at
}

func quietFor(run string) (float64, string, string) {
	mu.Lock()
	defer mu.Unlock()
	var at float64
	var agent, phase string
	// The pulse reads only what an AGENT said. Excluding the watchdog's own
	// instruments (samples, probes) was round one; round two was a service_log
	// line - the control's own "retry -> 0 waits" bookkeeping - becoming the
	// run's newest row, so ten minutes later the silence was judged with an
	// empty agent and the BLIND branch shot the run (8c7c591f, minute 161).
	// Any agentless row can only ever blind the aim or fake the pulse, so
	// none of them count: silence is measured from the last thing a session
	// actually said, and the aim lands on that session. A run with no agented
	// events yet has no pulse to judge - better no judgement than a blind one.
	err := db.QueryRow(`SELECT at, coalesce(agent,''), coalesce(phase,'') FROM events
	                    WHERE run=? AND coalesce(agent,'') != ''
	                    ORDER BY id DESC LIMIT 1`, run).Scan(&at, &agent, &phase)
	if err != nil {
		return 0, "", ""
	}
	return float64(time.Now().UnixNano())/1e9 - at, agent, phase
}

// openSpans is what this run has begun and not yet finished, by name.
//
// Asked of the database rather than replayed in here. Replaying meant reading
// every request this run had ever made — fifteen thousand rows, every tick, to
// find the two that were still open — and doing it again for phases and again
// for sessions. The answer was always "the ones with no end", which is a
// sentence SQL can say by itself.
// openPhases is the phase this run is in and how long it has been in it.
//
// Derived, not reported. Every event already carries the phase it happened in —
// that is what the charts are coloured by — so a phase begins at its first event
// and ends at its phase_end, and asking the pipeline to send a phase_start as
// well would be asking it to repeat something it has already said 15,000 times.
// The pair-of-events version never worked precisely because nothing sent the
// first half, and timeouts.phase had quietly never fired.
func openPhases(run string) map[string]float64 {
	mu.Lock()
	defer mu.Unlock()
	// Only a phase somebody OPENED counts as open. Any event carries a phase
	// column — an orchestrator's deploy step logs under phase "envdeploy"
	// without ever starting a phase of that name — and counting those held a
	// phantom phase open for a whole run: the deploy finished in fourteen
	// seconds, the "phase" aged past its limit twice, and stop_phase went out
	// against a phase no worker had, twice, as a no-op.
	//
	// Keyed by phase AND branch. A fan-out runs the same phase on every
	// branch at once, and keyed by the name alone the first branch to finish
	// closed the phase for all of them: on run 5d7ab949 claim-9's implementing
	// ended at 30 minutes and ui's went on to 126 against a 90-minute limit,
	// unjudged. The key is phase@branch for a branch's phase, the bare phase
	// otherwise - the same spelling sessions use for agent@branch.
	phaseRows, err := db.Query(`
		SELECT coalesce(phase,''), coalesce(branch,''), min(at) FROM events
		WHERE run=? AND kind='phase_start' AND coalesce(phase,'') <> ''
		  AND coalesce(phase,'') || '@' || coalesce(branch,'') NOT IN (
		      SELECT coalesce(phase,'') || '@' || coalesce(branch,'')
		      FROM events WHERE run=? AND kind='phase_end')
		GROUP BY 1, 2`, run, run)
	if err != nil {
		return nil
	}
	defer func() { logClose(phaseRows.Close()) }()
	now := float64(time.Now().UnixNano()) / 1e9
	live := map[string]float64{}
	for phaseRows.Next() {
		var phase, branch string
		var at float64
		if err := phaseRows.Scan(&phase, &branch, &at); err == nil {
			live[phaseKey(phase, branch)] = now - at
		}
	}
	_ = phaseRows.Err() // a cut-off read is the shorter answer it always was
	return live
}

// phaseKey is how an open phase is named: phase@branch inside a fan-out, the
// phase alone outside one. splitPhaseKey is its inverse.
func phaseKey(phase, branch string) string {
	if branch == "" {
		return phase
	}
	return phase + "@" + branch
}

func splitPhaseKey(key string) (string, string) {
	if atSign := strings.Index(key, "@"); atSign >= 0 {
		return key[:atSign], key[atSign+1:]
	}
	return key, ""
}

// sessionQuiet is how long a session has said nothing: seconds since its last
// event of any kind - the session key on a call, or the agent and branch
// columns a request or a log line carries. Returns -1 when nothing matches,
// so the caller can fall back to the span's age rather than judging silence
// nobody measured.
func sessionQuiet(run, session string) float64 {
	agent, branch := session, ""
	if atSign := strings.Index(session, "@"); atSign >= 0 {
		agent, branch = session[:atSign], session[atSign+1:]
	}
	mu.Lock()
	defer mu.Unlock()
	var last float64
	err := db.QueryRow(`SELECT max(at) FROM events
	                    WHERE run=? AND (session=?
	                       OR (coalesce(agent,'')=? AND coalesce(branch,'')=?))`,
		run, session, agent, branch).Scan(&last)
	if err != nil || last == 0 {
		return -1
	}
	return float64(time.Now().UnixNano())/1e9 - last
}

// testRunning: a test item opened in this run and not yet closed, no older than
// the longest one test module may take. It is the one honest reason for a session
// to say nothing for longer than timeouts.turn: a suite run inside a single tool
// call. Container CPU was the stand-in for it, and the stand-in lied: browsers of
// other claims and the hung tool itself kept the runner above quiet_cpu, so a
// reporting session that waited 53 minutes on a tool that never answered was
// "busy" the whole time and timeouts.turn never fired (APF-3296, run 58344b33).
func testRunning(conf Config, run string) bool {
	limit, ok := conf.num("timeouts", "module")
	if !ok || limit <= 0 {
		limit = 1200
	}
	for _, age := range openSpans(run, "item_start", "item_end", "session") {
		if age <= limit {
			return true
		}
	}
	return false
}

func openSpans(run, startKind, endKind, column string) map[string]float64 {
	mu.Lock()
	defer mu.Unlock()
	spanRows, err := db.Query(fmt.Sprintf(`
		SELECT coalesce(%[1]s,''), max(at) FROM events
		WHERE run=? AND kind=? AND coalesce(%[1]s,'') <> ''
		  AND coalesce(%[1]s,'') NOT IN (
		      SELECT coalesce(%[1]s,'') FROM events WHERE run=? AND kind=?)
		GROUP BY 1`, column), run, startKind, run, endKind)
	if err != nil {
		return nil
	}
	defer func() { logClose(spanRows.Close()) }()
	now := float64(time.Now().UnixNano()) / 1e9
	live := map[string]float64{}
	for spanRows.Next() {
		var key string
		var at float64
		if err := spanRows.Scan(&key, &at); err == nil {
			live[key] = now - at
		}
	}
	_ = spanRows.Err() // a cut-off read is the shorter answer it always was
	return live
}

// retryWaits: seconds each open session of a run has spent, inside the last
// `window` seconds, waiting behind the CLI's own API retries - request_end
// rows whose detail names api_retry. The wait is the back-off before the
// retry the row announces, which the runner records as the time the message
// took to arrive. Sessions with nothing to say are absent.
func retryWaits(run string, window float64) map[string]float64 {
	mu.Lock()
	defer mu.Unlock()
	since := float64(time.Now().UnixNano())/1e9 - window
	retryRows, err := db.Query(`
		SELECT coalesce(agent,'') || CASE WHEN coalesce(branch,'')<>'' THEN '@'||branch ELSE '' END,
		       sum(coalesce(jnum(payload->'seconds'), 0))
		FROM events
		WHERE run=? AND kind='request_end' AND at>=?
		  AND coalesce((payload->>'detail'),'') ILIKE '%api_retry%'
		GROUP BY 1`, run, since)
	if err != nil {
		return nil
	}
	defer func() { logClose(retryRows.Close()) }()
	waits := map[string]float64{}
	for retryRows.Next() {
		var session string
		var secs float64
		if retryRows.Scan(&session, &secs) == nil && session != "" {
			waits[session] = secs
		}
	}
	_ = retryRows.Err() // a cut-off read is the shorter answer it always was
	return waits
}

// shortPhases: phases of a run that CLOSED in under `floor` seconds having
// run at least one agent session - phase_end rows whose `seconds` is under
// the floor, for phases with a session_start. Shell phases are not here on
// purpose: a branch checkout, a fold or a rule gate is meant to take a
// second. An agent phase that took less than a minute is a phase in which
// no agent did the work, and that is a run to stop and read, not to let
// through to the next phase at full price.
func shortPhases(run string, floor float64) map[string]float64 {
	mu.Lock()
	defer mu.Unlock()
	// The FIRST time a branch enters a phase, and only that one.
	//
	// The floor is against a phase that answered without doing the work, so
	// the next phase starts on nothing. A phase re-entered after a gate or a
	// heal lap is the opposite case: the branch comes back to change one
	// thing, and honest work there is about a minute. Run aab603f0 was closed
	// for claim-13's second pass through implementing at 56 seconds while
	// claim-12's second pass, 63 seconds, had just cleared the same floor -
	// the rule was firing on noise, and taking a two-hour run with it.
	//
	// One row per (phase, branch), the earliest, judged on its own seconds -
	// and only when the phase took no turn at all.
	//
	// The clock alone could not tell the two apart, and the difference is the
	// whole rule. A phase that answered without doing the work takes seconds
	// AND writes nothing; a repair that mended one line takes seconds and
	// writes a turn. Reading only the seconds meant the floor had to be
	// different for every kind of phase, which is how it came to have a
	// general value and three per-phase exceptions written as a YAML anchor
	// the config reader could not read - so the exceptions were dead, and run
	// 558879e7 was ended by a floor nobody had chosen for that phase.
	//
	// A turn is the thing the floor was always reaching for. With it there is
	// one number for every phase, and the number only has to be long enough
	// that a phase which truly did nothing has finished failing.
	phaseRows, err := db.Query(`
		SELECT coalesce(e.phase,''), coalesce(jnum(e.payload->'seconds'), 0)
		FROM events e
		WHERE e.run=? AND e.kind='phase_end' AND coalesce(e.phase,'') <> ''
		  AND coalesce(jnum(e.payload->'seconds'), 0) < ?
		  AND e.id = (SELECT min(f.id) FROM events f
		              WHERE f.run=e.run AND f.kind='phase_end'
		                AND coalesce(f.phase,'')=coalesce(e.phase,'')
		                AND coalesce(f.branch,'')=coalesce(e.branch,''))
		  AND EXISTS (SELECT 1 FROM events s WHERE s.run=e.run
		              AND s.kind='session_start' AND coalesce(s.phase,'')=coalesce(e.phase,''))
		  AND NOT EXISTS (SELECT 1 FROM turns t WHERE t.run=e.run
		                  AND coalesce(t.phase,'')=coalesce(e.phase,'')
		                  AND coalesce(t.branch,'')=coalesce(e.branch,''))`,
		run, floor)
	if err != nil {
		return nil
	}
	defer func() { logClose(phaseRows.Close()) }()
	shortest := map[string]float64{}
	for phaseRows.Next() {
		var phase string
		var secs float64
		if phaseRows.Scan(&phase, &secs) == nil {
			if shortestSoFar, known := shortest[phase]; !known || secs < shortestSoFar {
				shortest[phase] = secs
			}
		}
	}
	_ = phaseRows.Err() // a cut-off read is the shorter answer it always was
	return shortest
}

// lastHeard is when the WORKER last said anything at all under a run, as an
// absolute time. Heartbeats count here - the question is whether the process
// spoke, not whether it worked - and only ammit's own instruments are left
// out. ok is false for a row that has no event of its own.
func lastHeard(run string) (float64, bool) {
	mu.Lock()
	defer mu.Unlock()
	var at float64
	err := db.QueryRow(`SELECT at FROM events
	                    WHERE run=? AND kind NOT IN ('sample','netprobe')
	                    ORDER BY id DESC LIMIT 1`, run).Scan(&at)
	if err != nil {
		return 0, false
	}
	return at, true
}

// chainStart is when the ticket's chain of runs began: a resume names the run
// it continues (run_start tags.resolved.source_run), and the chain is followed
// back to the run that named none. A limit on a ticket is a limit on the
// chain - timeouts.run measured one run, every resume and every watchdog cycle
// started that clock again, and APF-3301 (2026-10-27) ran from 02:18 to past
// 07:00 against a four-hour limit that nothing ever reached. Bounded, so a
// loop in the record cannot hang the judge.
func chainStart(run string, started float64) (string, float64) {
	root := run
	for hop := 0; hop < 64; hop++ {
		// A run queued with "fresh_budget": true begins its own chain: it
		// resumes after a fix to the flow, and the ticket is not charged for
		// the hours its earlier runs lost to the flow's bugs (the person's
		// rule, 2026-10-31: a restart after fixes starts the four hours anew).
		if freshBudget(root) {
			return root, started
		}
		var src string
		mu.Lock()
		settleScan(db.QueryRow(`SELECT coalesce((payload->'tags'->'resolved'->>'source_run'),'')
		             FROM events WHERE run=? AND kind='run_start' ORDER BY id ASC LIMIT 1`,
			root).Scan(&src))
		if src == "" || src == root {
			mu.Unlock()
			return root, started
		}
		var at float64
		err := db.QueryRow(`SELECT started FROM runs WHERE run=?`, src).Scan(&at)
		mu.Unlock()
		if err != nil {
			return root, started
		}
		root, started = src, at
	}
	return root, started
}

// outageSummaries are how a run says it stopped for want of the outside
// world - the VPN, the product's hosts - before it read or tested anything.
// Such a run spent none of the ticket's budget; one an outage cut off after
// it worked (a transient API error mid-phase) counts what it worked.
var outageSummaries = []string{"Nothing was read or tested"}

func outageRun(summary string) bool {
	for _, outage := range outageSummaries {
		if strings.Contains(summary, outage) {
			return true
		}
	}
	return false
}

// chainSpent is the time the ticket's chain of runs worked: each run's own
// span, the live one up to now, summed - never the wall clock since the chain
// began. The clock counted the gaps between runs and the hours runs sat waiting
// for the VPN: APF-3499's chain (2026-11-14/15) was stopped at 24.3h "over its
// four-hour budget" after fourteen runs had each waited an hour for
// github.twdcgrid.net and tested nothing. A run that ended on an outage counts
// nothing. Walks the same links chainStart does.
func chainSpent(run string, started float64) (string, float64) {
	root, spent := run, nowWall()-started
	for hop := 0; hop < 64; hop++ {
		if freshBudget(root) {
			return root, spent
		}
		var src string
		mu.Lock()
		settleScan(db.QueryRow(`SELECT coalesce((payload->'tags'->'resolved'->>'source_run'),'')
		             FROM events WHERE run=? AND kind='run_start' ORDER BY id ASC LIMIT 1`,
			root).Scan(&src))
		if src == "" || src == root {
			mu.Unlock()
			return root, spent
		}
		var began float64
		var ended sql.NullFloat64
		var summary sql.NullString
		err := db.QueryRow(`SELECT started, finished, summary FROM runs WHERE run=?`, src).
			Scan(&began, &ended, &summary)
		mu.Unlock()
		if err != nil {
			return root, spent
		}
		if ended.Valid && ended.Float64 > began && !outageRun(summary.String) {
			spent += ended.Float64 - began
		}
		root = src
	}
	return root, spent
}

// freshBudget is a run whose queue row asked for a budget of its own.
func freshBudget(run string) bool {
	var payload string
	mu.Lock()
	settleScan(db.QueryRow(`SELECT coalesce(payload,'') FROM queue WHERE run=? ORDER BY id DESC LIMIT 1`, run).Scan(&payload))
	mu.Unlock()
	var p map[string]any
	if json.Unmarshal([]byte(payload), &p) != nil {
		return false
	}
	fresh, _ := p["fresh_budget"].(bool)
	return fresh
}
