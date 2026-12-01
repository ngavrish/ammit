package main

import "encoding/json"

var limitTitles = map[string]string{
	"limits.usd_per_run":         "Cost cap per run",
	"limits.turns_per_run":       "Turn cap per run",
	"limits.turns_per_run_min":   "Turn floor per run",
	"limits.turns_per_session":   "Turn cap per session",
	"limits.turn_tokens":         "Context cap per turn",
	"limits.memory_mb":           "Memory cap per container",
	"limits.net_probe_ms":        "Network probe ceiling",
	"limits.quiet_cpu":           "Quiet CPU threshold",
	"limits.retry_max":           "Revival cap",
	"loops.heal_laps_per_branch": "Heal lap cap per branch",
	"loops.laps_branchheal":      "Heal lap cap per branch",
	"loops.laps_implrulefix":     "Rule repair lap cap per branch",
	"loops.laps_gatefix":         "Build-gate repair lap cap per branch",
	"limits.spin_window":         "Spin window",
	"limits.spin_requests":       "Spin request cap",
	"timeouts.run":               "Run timeout",
	"timeouts.phase":             "Phase timeout",
	"timeouts.session":           "Session timeout",
	"timeouts.turn":              "Turn timeout",
	"timeouts.request":           "Request timeout",
	"timeouts.request_tool":      "Tool request timeout",
	"timeouts.wait":              "Waiting inside a tool call",
	"timeouts.module":            "Module timeout",
	"timeouts.deploy":            "Deploy timeout",
	"timeouts.idle":              "Idle cooldown",
	"timeouts.test":              "Test timeout",
	"timeouts.heartbeat":         "Heartbeat timeout",
	"timeouts.worker_gone":       "Worker-gone timeout",
	"timeouts.run_close":         "Stop acknowledgement timeout",
}

func limitTitlesJS() string {
	encoded, _ := json.Marshal(limitTitles)
	return string(encoded)
}
