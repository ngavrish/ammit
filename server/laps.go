package main

import (
	"fmt"
	"log"
	"sort"
	"strings"
)

const lapsPrefix = "laps_"

func lapCaps(conf Config) map[string]float64 {
	caps := map[string]float64{}
	for loop := range conf["loops"] {

		if !strings.HasPrefix(loop, lapsPrefix) || loop == lapsPrefix+"watchdog" {
			continue
		}
		if lapCap, ok := conf.num("loops", loop); ok && lapCap > 0 {
			caps[strings.TrimPrefix(loop, lapsPrefix)] = lapCap
		}
	}
	if _, ok := caps["branchheal"]; !ok {
		if lapCap, ok := conf.num("loops", "heal_laps_per_branch"); ok && lapCap > 0 {
			caps["branchheal"] = lapCap
		}
	}
	return caps
}

func healCap(conf Config) (float64, string) {
	if lapCap, ok := conf.num("loops", lapsPrefix+"branchheal"); ok {
		return lapCap, "loops." + lapsPrefix + "branchheal"
	}
	lapCap, _ := conf.num("loops", "heal_laps_per_branch")
	return lapCap, "loops.heal_laps_per_branch"
}

func phaseStarts(run, phase, attemptPhase string) map[string]int {
	mu.Lock()
	defer mu.Unlock()
	startRows, err := db.Query(`
		SELECT coalesce(e.branch,''), count(*) FROM events e
		WHERE e.run=? AND e.kind='phase_start' AND e.phase=?
		  AND e.at > coalesce((SELECT max(a.at) FROM events a
		      WHERE a.run=e.run AND a.kind='phase_start' AND a.phase=?
		        AND coalesce(a.branch,'')=coalesce(e.branch,'')), 0)
		GROUP BY 1`, run, phase, attemptPhase)
	if err != nil {
		return nil
	}
	defer func() { logClose(startRows.Close()) }()
	starts := map[string]int{}
	for startRows.Next() {
		var branch string
		var n int
		if startRows.Scan(&branch, &n) == nil {
			starts[branch] = n
		}
	}
	_ = startRows.Err()
	return starts
}

type lapBreach struct {
	Phase, Branch string
	Laps          int
	Cap           float64
}

func (b lapBreach) subject() string { return phaseKey(b.Phase, b.Branch) }
func (b lapBreach) rule() string    { return "loops." + lapsPrefix + b.Phase }

func lapsOver(run string, caps map[string]float64, attemptPhase string) []lapBreach {
	var out []lapBreach
	for phase, limit := range caps {
		for branch, laps := range phaseStarts(run, phase, attemptPhase) {
			if float64(laps) > limit {
				out = append(out, lapBreach{phase, branch, laps, limit})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].subject() < out[j].subject() })
	return out
}

func lapsJudged(run, rule, subject string) bool {
	mu.Lock()
	defer mu.Unlock()
	var n int
	settleScan(db.QueryRow(`SELECT count(*) FROM judgements WHERE run=? AND rule=? AND subject=?`,
		run, rule, subject).Scan(&n))
	return n > 0
}

func judgeRepairLaps(run string, conf Config, ctx map[string]string) error {
	caps := lapCaps(conf)
	if len(caps) == 0 {
		return skipped("no repair has a lap cap")
	}
	action := conf.str("actions", "on_repair_laps", "stop_branch")

	attempt := conf.str("loops", "attempt_phase", "implementing")
	for _, over := range lapsOver(run, caps, attempt) {
		if lapsJudged(run, over.rule(), over.subject()) {
			continue
		}
		ctx["branch"], ctx["phase"] = over.Branch, over.subject()
		judge("branch", run, over.subject(), over.rule(), over.Cap, float64(over.Laps),
			action, act(action, conf, ctx))
		say := map[string]string{}
		for field, fieldValue := range ctx {
			say[field] = fieldValue
		}
		say["verdict"] = "REPAIR-LAPS"

		say["summary"] = fmt.Sprintf("%s: %s started for the %d time against a limit of %.0f — branch stopped",
			over.Branch, over.Phase, over.Laps, over.Cap)

		log.Printf("ammit: notify: %s", act("notify", conf, say))
	}
	return nil
}
