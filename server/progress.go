package main

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const progressDefault = 600

func progressLoop(confPath, logPath string) {
	for {
		every := float64(progressDefault)
		if conf := loadConfig(confPath); len(conf) > 0 {
			if configured, ok := conf.num("timeouts", "progress"); ok && configured > 0 {
				every = configured
			}
		}
		time.Sleep(time.Duration(every) * time.Second)
		for _, openRun := range openRuns() {
			progress := progressText(openRun)
			store(event{"kind": "progress", "run": openRun.run, "text": progress})
			noteSkip("appendProgress", appendProgress(logPath, progress))
		}
	}
}

func appendProgress(path, text string) error {
	if path == "" {
		return skipped("no progress file is configured")
	}
	logFile, err := os.OpenFile(filepath.Clean(path), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("ammit: progress log %s: %v", path, err)
		return nil
	}
	stamp := time.Now().UTC().Format("2006-01-02 15:04:05Z")
	_, werr := fmt.Fprintf(logFile, "%s %s\n", stamp, strings.ReplaceAll(text, "\n", "\n    "))
	if cerr := logFile.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		log.Printf("ammit: progress log %s: %v", path, werr)
	}
	return nil
}

func progressText(r openRun) string {
	now := nowWall()
	lines := []string{fmt.Sprintf("%s %s: %s in, $%.2f, %d turns",
		orDash(r.name), run8(r.run), minutes(now-r.started), r.usd, r.turns)}
	phases := currentPhases(r.run)
	if len(phases) == 0 {
		lines = append(lines, "no phase open")
	}
	for _, phase := range phases {
		lines = append(lines, fmt.Sprintf("in %s for %s (lap %d)", phase.key, minutes(now-phase.at), phase.lap))
	}
	if phase, redText, redAt := lastRed(r.run); phase != "" {
		lines = append(lines, fmt.Sprintf("last red: %s, %s ago: %s", phase, minutes(now-redAt), clip(redText, 200)))
	}
	for _, call := range inFlight(r.run) {
		lines = append(lines, fmt.Sprintf("%s waiting %s on: %s", call.agent, minutes(now-call.at), clip(call.doing, 160)))
	}
	if pulse := heartbeatAge(r.run); pulse >= 0 {
		lines = append(lines, fmt.Sprintf("heartbeat %s ago", minutes(pulse)))
	}
	return strings.Join(lines, "\n")
}

type livePhase struct {
	key string
	at  float64
	lap int
}

func currentPhases(run string) []livePhase {
	mu.Lock()
	defer mu.Unlock()

	phaseRows, err := db.Query(`
		SELECT s.phase, s.branch, max(s.at), count(*) FROM (
		  SELECT run, coalesce(phase,'') AS phase, coalesce(branch,'') AS branch, at, id
		  FROM events WHERE run=? AND kind='phase_start' AND coalesce(phase,'') <> '') AS s
		GROUP BY s.run, s.phase, s.branch
		HAVING max(s.id) > coalesce((SELECT max(e.id) FROM events e
		        WHERE e.run=s.run AND e.kind='phase_end'
		          AND coalesce(e.phase,'')=s.phase
		          AND coalesce(e.branch,'')=s.branch), 0)
		ORDER BY 3`, run)
	if err != nil {
		return nil
	}
	defer func() { logClose(phaseRows.Close()) }()
	var out []livePhase
	for phaseRows.Next() {
		var phase, branch string
		var p livePhase
		if phaseRows.Scan(&phase, &branch, &p.at, &p.lap) == nil {
			p.key = phaseKey(phase, branch)
			out = append(out, p)
		}
	}
	_ = phaseRows.Err()
	return out
}

func lastRed(run string) (string, string, float64) {
	mu.Lock()
	defer mu.Unlock()
	var phase, text string
	var at float64
	err := db.QueryRow(`SELECT coalesce(phase,''), coalesce((payload->>'text'),
	                           (payload->>'error'),''), at
	                    FROM events WHERE run=? AND kind='phase_end'
	                      AND (payload->'ok' IN ('0', 'false', '"false"')
	                           OR payload->'failed' IN ('1', 'true', '"true"')
	                           OR (payload->>'text') ILIKE '%RED%')
	                    ORDER BY id DESC LIMIT 1`, run).Scan(&phase, &text, &at)
	if err != nil {
		return "", "", 0
	}
	return phase, text, at
}

type liveCall struct {
	agent string
	at    float64
	doing string
}

func inFlight(run string) []liveCall {
	spans := openSpans(run, "request_start", "request_end", "session")
	calls := make([]liveCall, 0, len(spans))
	for request := range spans {
		if spanIsOrphaned(run, request) {
			continue
		}
		agent, branch, startedAt := spanFacts(run, request)
		if branch != "" {
			agent += "@" + branch
		}
		doing := lastAsked(run, request)
		if doing == "" {
			doing = "the model"
		}
		calls = append(calls, liveCall{agent, startedAt, doing})
	}
	return calls
}

func lastAsked(run, request string) string {
	mu.Lock()
	defer mu.Unlock()
	var started float64
	var agent string
	if db.QueryRow(`SELECT at, coalesce(agent,'') FROM events
	                WHERE run=? AND kind='request_start' AND session=?
	                ORDER BY id DESC LIMIT 1`, run, request).Scan(&started, &agent) != nil {
		return ""
	}
	var text sql.NullString
	settleScan(db.QueryRow(`SELECT (payload->>'text') FROM events
	             WHERE run=? AND kind='log' AND agent=? AND at<=?
	               AND (payload->>'level')='tool'
	             ORDER BY id DESC LIMIT 1`, run, agent, started).Scan(&text))
	return text.String
}

var (
	waitWords = regexp.MustCompile(`(?i)\bgh\s+(run|pr)\s+(watch|checks\b.{0,200}?--watch)|\binotifywait\b|\btail\s+-f\b|\b(until|while|for)\b.{0,400}?\bdo\b.{0,400}?\bsleep\b`)
	longSleep = regexp.MustCompile(`(?i)\bsleep\s+(\d+)`)
)

func waitingCall(run, request string) (bool, string) {
	doing := lastAsked(run, request)
	if !strings.HasPrefix(doing, "Bash") {
		return false, ""
	}
	if waitWords.MatchString(doing) {
		return true, doing
	}
	for _, match := range longSleep.FindAllStringSubmatch(doing, -1) {
		if seconds, err := strconv.Atoi(match[1]); err == nil && seconds >= 60 {
			return true, doing
		}
	}
	return false, ""
}

func run8(run string) string {
	if len(run) > 8 {
		return run[:8]
	}
	return run
}

func minutes(seconds float64) string {
	if seconds < 60 {
		return fmt.Sprintf("%.0fs", seconds)
	}
	return fmt.Sprintf("%.0fm", seconds/60)
}

func clip(text string, max int) string {
	text = firstLine(strings.TrimSpace(text))
	if len(text) > max {
		text = text[:max]
	}
	return text
}
