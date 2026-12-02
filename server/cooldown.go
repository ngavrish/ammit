package main

import (
	"fmt"
	"strings"
)

var cooledFor = -1.0

func cooldown(conf Config) error {
	idle, ok := conf.num("timeouts", "idle")
	if !ok || idle <= 0 {
		return skipped("timeouts.idle is unset or not positive: no cooldown")
	}
	if len(openRuns()) > 0 {
		return skipped("a run is open: the stand is not idle")
	}
	var pending int
	var lastRun, lastQueued float64
	mu.Lock()
	settleScan(db.QueryRow(`SELECT count(*) FROM queue WHERE state IN ('waiting','running')`).
		Scan(&pending))
	settleScan(db.QueryRow(`SELECT coalesce(max(started),0) FROM runs`).Scan(&lastRun))
	settleScan(db.QueryRow(`SELECT coalesce(max(coalesce(started,requested)),0) FROM queue`).
		Scan(&lastQueued))
	mu.Unlock()
	if pending > 0 {
		return skipped("a run is queued: the stand is not idle")
	}
	last := lastRun
	if lastQueued > last {
		last = lastQueued
	}
	since := nowWall() - last
	if awake := nowWall() - upSince(); awake < since {
		since = awake
	}
	if since <= idle || cooledFor == last {
		return skipped("not idle long enough, or this idle stretch was already cooled")
	}
	lastKey := fmt.Sprintf("%.0f", last)
	if recently("timeouts.idle", lastKey, idle) {
		return skipped("this idle stretch was cooled recently")
	}
	action := conf.str("actions", "on_idle", "cooldown")
	ctx := map[string]string{"name": "stack", "run": "-"}
	for field, fieldValue := range conf["context"] {
		ctx[field] = fieldValue
	}
	outcome := act(action, conf, ctx)
	judge("stack", "", "product", "timeouts.idle", idle, since, action, outcome)
	if !strings.HasPrefix(outcome, "failed") {
		cooledFor = last
	}
	return nil
}
