package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

const stagePrefix = "stage_"

type stageSpan struct {
	Name   string
	Limit  float64
	Age    float64
	Open   string
	Unread error
}

func (span stageSpan) rule() string { return "timeouts." + stagePrefix + span.Name }

func stagePhases(conf Config, stage string) []string {
	return strings.Fields(strings.ReplaceAll(conf.str("stages", stage, ""), ",", " "))
}

func stageOpenFor(run string, phases []string, now float64) (float64, string, error) {
	if len(phases) == 0 {
		return 0, "", nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(phases)), ",")
	queryValues := make([]any, 0, len(phases)+1)
	queryValues = append(queryValues, run)
	for _, phase := range phases {
		queryValues = append(queryValues, phase)
	}
	mu.Lock()
	defer mu.Unlock()
	eventRows, err := db.Query(`SELECT at, kind, coalesce(phase,''), coalesce(branch,'') FROM events
		WHERE run=? AND kind IN ('phase_start','phase_end')
		AND coalesce(phase,'') IN (`+marks+`) ORDER BY at, id`, queryValues...)
	if err != nil {
		return 0, "", err
	}
	defer func() { logClose(eventRows.Close()) }()
	openKeys := map[string]bool{}
	var total, openedAt float64
	for eventRows.Next() {
		var at float64
		var kind, phase, branch string
		if err := eventRows.Scan(&at, &kind, &phase, &branch); err != nil {
			return 0, "", err
		}
		spanKey := phaseKey(phase, branch)
		if kind == "phase_start" {
			if len(openKeys) == 0 {
				openedAt = at
			}
			openKeys[spanKey] = true
			continue
		}
		if !openKeys[spanKey] {
			continue
		}
		delete(openKeys, spanKey)
		if len(openKeys) == 0 {
			total += at - openedAt
		}
	}
	if err := eventRows.Err(); err != nil {
		return 0, "", err
	}
	if len(openKeys) == 0 {
		return total, "", nil
	}
	firstOpen := ""
	for spanKey := range openKeys {
		if firstOpen == "" || spanKey < firstOpen {
			firstOpen = spanKey
		}
	}
	return total + now - openedAt, firstOpen, nil
}

func stagesOver(run string, conf Config) []stageSpan {
	now := float64(time.Now().UnixNano()) / 1e9
	over := make([]stageSpan, 0, len(conf["timeouts"]))
	for timeoutName := range conf["timeouts"] {
		if !strings.HasPrefix(timeoutName, stagePrefix) {
			continue
		}
		limit, ok := conf.num("timeouts", timeoutName)
		if !ok || limit <= 0 {
			continue
		}
		stage := strings.TrimPrefix(timeoutName, stagePrefix)
		age, running, unread := stageOpenFor(run, stagePhases(conf, stage), now)
		if unread == nil && (running == "" || age <= limit) {
			continue
		}
		over = append(over, stageSpan{Name: stage, Limit: limit, Age: age, Open: running, Unread: unread})
	}
	sort.Slice(over, func(left, right int) bool { return over[left].Name < over[right].Name })
	return over
}

func judgeStages(run string, conf Config, ctx map[string]string) bool {
	for _, span := range stagesOver(run, conf) {
		if span.Unread != nil {
			if recently(span.rule()+".unread", run+span.Name, span.Limit) {
				continue
			}
			judge("stage", run, span.Name, span.rule(), span.Limit, 0, "warn",
				"limit not checked: the stage's events could not be read: "+span.Unread.Error())
			continue
		}
		if recently(span.rule(), run+span.Name, span.Limit) {
			continue
		}
		action := conf.str("actions", "on_stage_timeout_"+span.Name,
			conf.str("actions", "on_stage_timeout", "stop_run"))
		phase, branch := splitPhaseKey(span.Open)
		ctx["phase"], ctx["branch"] = phase, branch
		judge("stage", run, span.Name, span.rule(), span.Limit, span.Age, action,
			act(action, conf, ctx))
		if endsRun(conf, action) {
			finish(run, "BLOCKED", fmt.Sprintf(
				"ammit: the %s stage ran %.0fs against a limit of %.0fs (in %s), and %s ends the run",
				span.Name, span.Age, span.Limit, span.Open, action))
			return true
		}
	}
	return false
}
