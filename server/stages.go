package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

const stagePrefix = "stage_"

type stageSpan struct {
	Name  string
	Limit float64
	Age   float64
	Open  string
}

func (span stageSpan) rule() string { return "timeouts." + stagePrefix + span.Name }

func stagePhases(conf Config, stage string) []string {
	return strings.Fields(strings.ReplaceAll(conf.str("stages", stage, ""), ",", " "))
}

func stageBegan(run string, phases []string) (float64, bool) {
	if len(phases) == 0 {
		return 0, false
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(phases)), ",")
	queryValues := make([]any, 0, len(phases)+1)
	queryValues = append(queryValues, run)
	for _, phase := range phases {
		queryValues = append(queryValues, phase)
	}
	mu.Lock()
	defer mu.Unlock()
	var began *float64
	err := db.QueryRow(`SELECT min(at) FROM events WHERE run=? AND kind='phase_start'
		AND coalesce(phase,'') IN (`+marks+`)`, queryValues...).Scan(&began)
	if err != nil || began == nil {
		return 0, false
	}
	return *began, true
}

func stagesOver(run string, conf Config) []stageSpan {
	open := openPhases(run)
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
		phases := stagePhases(conf, stage)
		member := map[string]bool{}
		for _, phase := range phases {
			member[phase] = true
		}
		running := ""
		for phaseKey := range open {
			if phase, _ := splitPhaseKey(phaseKey); member[phase] && (running == "" || phaseKey < running) {
				running = phaseKey
			}
		}
		if running == "" {
			continue
		}
		began, ok := stageBegan(run, phases)
		if !ok || now-began <= limit {
			continue
		}
		over = append(over, stageSpan{Name: stage, Limit: limit, Age: now - began, Open: running})
	}
	sort.Slice(over, func(left, right int) bool { return over[left].Name < over[right].Name })
	return over
}

func judgeStages(run string, conf Config, ctx map[string]string) bool {
	for _, span := range stagesOver(run, conf) {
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
