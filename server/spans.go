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
	_ = runRows.Err()
	return out
}

func lastBranch(run string) string {
	mu.Lock()
	defer mu.Unlock()
	var branch string
	settleScan(db.QueryRow(`SELECT coalesce(branch,'') FROM events WHERE run=? AND coalesce(branch,'') <> ''
	             ORDER BY id DESC LIMIT 1`, run).Scan(&branch))
	return branch
}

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

func itemFacts(run, item string) (string, string) {
	mu.Lock()
	defer mu.Unlock()
	var kind, agent string

	settleScan(db.QueryRow(`SELECT coalesce((payload->>'itemkind'),''), coalesce(agent,'')
	             FROM events WHERE run=? AND kind='item_start' AND session=?
	             ORDER BY id DESC LIMIT 1`, run, item).Scan(&kind, &agent))
	return kind, agent
}

func itemBudget(run, item string) float64 {
	mu.Lock()
	defer mu.Unlock()
	var budget float64
	settleScan(db.QueryRow(`SELECT coalesce(jnum(payload->'budget'), 0)
	             FROM events WHERE run=? AND kind='item_start' AND session=?
	             ORDER BY id DESC LIMIT 1`, run, item).Scan(&budget))
	return budget
}

func turnsPerSession(run string) map[string]float64 {
	mu.Lock()
	defer mu.Unlock()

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
	_ = turnRows.Err()
	return turns
}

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
	_ = sessionRows.Err()
	return spinning
}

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

func workerUp(conf Config) bool {
	running, ok := inspectWorker(conf, "{{.State.Running}}")
	if !ok {
		return true
	}
	return running == "true"
}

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

func heardFrom(run string) float64 {
	mu.Lock()
	defer mu.Unlock()
	var at float64

	err := db.QueryRow(`SELECT at FROM events
	                    WHERE run=? AND kind NOT IN ('sample','netprobe','heartbeat')
	                    ORDER BY id DESC LIMIT 1`, run).Scan(&at)
	if err != nil {
		return 0
	}
	return float64(time.Now().UnixNano())/1e9 - at
}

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

func runnerEventAge(run string) float64 {
	mu.Lock()
	defer mu.Unlock()
	var at float64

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

	err := db.QueryRow(`SELECT at, coalesce(agent,''), coalesce(phase,'') FROM events
	                    WHERE run=? AND coalesce(agent,'') != ''
	                    ORDER BY id DESC LIMIT 1`, run).Scan(&at, &agent, &phase)
	if err != nil {
		return 0, "", ""
	}
	return float64(time.Now().UnixNano())/1e9 - at, agent, phase
}

func openPhases(run string) (map[string]float64, error) {
	mu.Lock()
	defer mu.Unlock()

	phaseRows, err := db.Query(`
		SELECT coalesce(started.phase,''), coalesce(started.branch,''), min(started.at) FROM events started
		WHERE started.run=? AND started.kind='phase_start' AND coalesce(started.phase,'') <> ''
		  AND NOT EXISTS (
		      SELECT 1 FROM events ended
		      WHERE ended.run=started.run AND ended.kind='phase_end'
		        AND coalesce(ended.phase,'') = coalesce(started.phase,'')
		        AND coalesce(ended.branch,'') = coalesce(started.branch,'')
		        AND (ended.at > started.at OR (ended.at = started.at AND ended.id > started.id)))
		GROUP BY 1, 2`, run)
	if err != nil {
		return nil, err
	}
	defer func() { logClose(phaseRows.Close()) }()
	now := float64(time.Now().UnixNano()) / 1e9
	live := map[string]float64{}
	for phaseRows.Next() {
		var phase, branch string
		var at float64
		if err := phaseRows.Scan(&phase, &branch, &at); err != nil {
			return nil, err
		}
		live[phaseKey(phase, branch)] = now - at
	}
	return live, phaseRows.Err()
}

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
	_ = spanRows.Err()
	return live
}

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
	_ = retryRows.Err()
	return waits
}

func shortPhases(run string, floor float64) map[string]float64 {
	mu.Lock()
	defer mu.Unlock()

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
	_ = phaseRows.Err()
	return shortest
}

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

func chainStart(run string, started float64) (string, float64) {
	root := run
	for hop := 0; hop < 64; hop++ {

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

var outageSummaries = []string{"Nothing was read or tested"}

func outageRun(summary string) bool {
	for _, outage := range outageSummaries {
		if strings.Contains(summary, outage) {
			return true
		}
	}
	return false
}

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

func freshBudget(run string) bool {
	var payload string
	mu.Lock()
	settleScan(db.QueryRow(`SELECT coalesce(payload,'') FROM queue WHERE run=? ORDER BY id DESC LIMIT 1`, run).Scan(&payload))
	mu.Unlock()
	var p map[string]any
	if json.Unmarshal([]byte(payload), &p) != nil {
		return true
	}
	fresh, asked := p["fresh_budget"].(bool)
	return fresh || !asked
}
