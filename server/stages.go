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

// stageOpenFor is how long at least one of the stage's phases has been open:
// the union of their start-to-end spans, the one still open running to now.
// Time the run spends in other phases while none of the stage's is open -
// waiting on planning before envaccessknown may start - is not the stage's.
// APF-2603 run 71210d72 was stopped at 908s of wall clock of which 371s were
// the planning chain with no environment phase open.
func stageOpenFor(run string, phases []string, now float64) (float64, bool) {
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
	eventRows, err := db.Query(`SELECT at, kind, coalesce(phase,''), coalesce(branch,'') FROM events
		WHERE run=? AND kind IN ('phase_start','phase_end')
		AND coalesce(phase,'') IN (`+marks+`) ORDER BY at, id`, queryValues...)
	if err != nil {
		return 0, false
	}
	defer func() { logClose(eventRows.Close()) }()
	openKeys := map[string]bool{}
	seen := false
	var total, openedAt float64
	for eventRows.Next() {
		var at float64
		var kind, phase, branch string
		if eventRows.Scan(&at, &kind, &phase, &branch) != nil {
			continue
		}
		key := phaseKey(phase, branch)
		if kind == "phase_start" {
			seen = true
			if len(openKeys) == 0 {
				openedAt = at
			}
			openKeys[key] = true
			continue
		}
		if !openKeys[key] {
			continue
		}
		delete(openKeys, key)
		if len(openKeys) == 0 {
			total += at - openedAt
		}
	}
	if !seen {
		return 0, false
	}
	if len(openKeys) > 0 {
		total += now - openedAt
	}
	return total, true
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
		age, ok := stageOpenFor(run, phases, now)
		if !ok || age <= limit {
			continue
		}
		over = append(over, stageSpan{Name: stage, Limit: limit, Age: age, Open: running})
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
