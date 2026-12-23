package main

import (
	"sort"
	"sync"
)

var envelope = []string{"kind", "at", "run", "phase", "session", "agent", "branch"}

var perKind = map[string][]string{
	"run_start": {"name", "tags"},

	"run_end":       {"verdict", "summary", "seconds", "usd", "steps", "pool_back", "outage_hosts"},
	"flow":          {"mode", "phases"},
	"phase_start":   {},
	"phase_end":     {"seconds", "failed", "ok", "error", "text"},
	"session_start": {"model", "prefix"},
	"session_end": {"seconds", "turns", "usd", "failed", "error", "ok",
		"stopped", "model", "tokens_in", "tokens_out", "cache_read",
		"cache_write", "denied"},
	"turn": {"n", "note", "model", "request", "context", "tokens_in",
		"tokens_out", "out_est", "cache_read", "cache_write",
		"cache_write_1h", "geo"},
	"spend": {"usd", "tokens_in", "tokens_out", "cache_read", "cache_write"},
	"log":   {"level", "text", "seq"},
	"note":  {"text", "tags"},

	"request_start": {"wait", "model", "request"},
	"request_end": {"seconds", "out", "ok", "error", "detail", "wait", "model",
		"request", "msg"},

	"item_start": {"item", "itemkind", "budget"},
	"item_end":   {"item", "itemkind", "ok", "seconds", "failed", "error"},
	"gate":       {"verdict", "findings", "seconds"},

	"call":     {"tool", "input", "ok", "seconds", "why", "request", "rule"},
	"suite":    {"verdict", "total", "passed", "failed", "reason"},
	"heal_lap": {"lap", "cap", "decision"},

	"result": {"ticket", "feature", "suite", "file", "commit", "observed_at", "rows"},

	"limit": {"rule", "threshold", "observed", "action"},

	"rule_verdict": {"rule", "source", "label", "check", "detail"},
	"adhoc":        {"reason", "allowed", "head"},
	"compaction":   {"trigger", "fold", "pending", "rules"},
	"compression": {"comp_in", "comp_out", "dedup", "markers", "errors",
		"results"},
	"service_log": {"service", "level", "logger", "text"},

	"learning": {"item", "model", "base", "samples", "epochs", "loss",
		"minutes", "pairs", "local_rate", "sonnet_rate", "total", "fresh",
		"confirmed", "kb", "ticket", "transcripts", "funcreq",
		"role", "iters", "adapter", "base_rate", "tuned_rate", "identical",
		"verdict"},

	"sample":    {"container", "memory_mb", "memory_pct", "cpu_pct", "pids"},
	"netprobe":  {"host", "latency_ms", "ok"},
	"heartbeat": {},

	"replay": {"from_phase", "source_run"},

	"watchdog":     {"state", "cause", "cycle", "cap", "pr", "text"},
	"watchdog_fix": {"target", "detail"},

	"progress": {"text"},
}

var documentFields = []string{"run", "kind", "phase", "body"}

var (
	droppedMu    sync.Mutex
	droppedCount = map[string]int{}
)

func recordOf(e event) (event, []string) {
	allowed := map[string]bool{}
	for _, field := range envelope {
		allowed[field] = true
	}
	for _, field := range perKind[e.s("kind")] {
		allowed[field] = true
	}
	kept := event{}
	dropped := make([]string, 0, len(e))
	for field, fieldValue := range e {
		if allowed[field] {
			kept[field] = fieldValue
			continue
		}
		dropped = append(dropped, field)
	}
	if len(dropped) == 0 {
		return kept, nil
	}
	sort.Strings(dropped)
	droppedMu.Lock()
	for _, field := range dropped {
		droppedCount[e.s("kind")+"."+field]++
	}
	droppedMu.Unlock()
	return kept, dropped
}

func droppedSoFar() map[string]int {
	droppedMu.Lock()
	defer droppedMu.Unlock()
	counts := make(map[string]int, len(droppedCount))
	for field, count := range droppedCount {
		counts[field] = count
	}
	return counts
}

func recordPage() map[string]any {
	kinds := map[string][]string{}
	for kind, fields := range perKind {
		list := append([]string{}, fields...)
		sort.Strings(list)
		kinds[kind] = list
	}
	return map[string]any{
		"envelope":  envelope,
		"kinds":     kinds,
		"documents": documentFields,
		"dropped":   droppedSoFar(),
		"page":      "RECORD.md",
	}
}
