package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strings"
	"time"
)

func sweepQueue(conf Config) {
	mu.Lock()
	defer mu.Unlock()
	now := float64(time.Now().UnixNano()) / 1e9

	logExec(db.Exec(`UPDATE queue SET state='done', finished=?
	         WHERE state='running' AND coalesce(run,'') <> ''
	           AND run IN (SELECT run FROM runs WHERE finished IS NOT NULL)`, now))

	if limit, ok := conf.num("timeouts", "run"); ok && limit > 0 {
		logExec(db.Exec(`UPDATE queue SET state='done', finished=?
		         WHERE state='running' AND coalesce(run,'') = ''
		           AND coalesce(started, requested) < ?`, now, now-limit))
	}
}

func sweepAbandoned(conf Config) error {
	limit, ok := conf.num("timeouts", "run")
	if !ok || limit <= 0 {
		return skipped("timeouts.run is unset or not positive: no run is abandoned by age")
	}
	mu.Lock()
	lastHeard, err := db.Query(`SELECT r.run, coalesce(max(e.at), r.started)
	                       FROM runs r LEFT JOIN events e ON e.run = r.run
	                       WHERE r.finished IS NULL GROUP BY r.run`)
	type quiet struct {
		run string
		at  float64
	}
	var found []quiet
	if err == nil {
		for lastHeard.Next() {
			var q quiet
			if lastHeard.Scan(&q.run, &q.at) == nil {
				found = append(found, q)
			}
		}
		_ = lastHeard.Err()
		closeRows(lastHeard)
	}
	mu.Unlock()

	now := nowWall()
	uptime := now - upSince()
	for _, abandoned := range found {
		silent := math.Min(now-abandoned.at, uptime)
		if silent <= limit {
			continue
		}
		finish(abandoned.run, "ABANDONED", fmt.Sprintf(
			"nothing has reported on this run for %.0f minutes, which is longer "+
				"than timeouts.run — closed as abandoned, not as finished",
			silent/60))
	}
	return nil
}

var queueStart = act

func pumpQueue(conf Config) {
	noteSkip("pumpQueueSkipping", pumpQueueSkipping(conf, map[string]bool{}))
}

func pumpQueueSkipping(conf Config, held map[string]bool) error {
	stands := loadStands()
	mu.Lock()
	since := float64(time.Now().Add(-24*time.Hour).UnixNano()) / 1e9
	busy := map[string]int{}
	if runRows, err := db.Query(`SELECT coalesce((SELECT `+whereOf("e.payload")+` FROM events e
	                 WHERE e.run = r.run AND e.kind = 'run_start' LIMIT 1), '')
	               FROM runs r WHERE r.finished IS NULL AND r.started > ?`, since); err == nil {
		for runRows.Next() {
			var runTag string
			if runRows.Scan(&runTag) == nil {
				busy[standOfRun(stands, runTag)]++
			}
		}
		_ = runRows.Err()
		closeRows(runRows)
	}

	if standRows, err := db.Query(`SELECT coalesce(payload,'') FROM queue
	                           WHERE state='running' AND coalesce(run,'') = '' AND started > ?`,
		float64(time.Now().Add(-3*time.Minute).UnixNano())/1e9); err == nil {
		for standRows.Next() {
			var p string
			if standRows.Scan(&p) == nil {
				busy[standOfPayload(stands, p)]++
			}
		}
		_ = standRows.Err()
		closeRows(standRows)
	}
	type item struct {
		id            int64
		name, payload string
	}
	var waiting []item
	if waitingRows, err := db.Query(`SELECT id, name, coalesce(payload,'') FROM queue
	                           WHERE state='waiting' ORDER BY requested LIMIT 100`); err == nil {
		for waitingRows.Next() {
			var it item
			if waitingRows.Scan(&it.id, &it.name, &it.payload) == nil {
				waiting = append(waiting, it)
			}
		}
		_ = waitingRows.Err()
		closeRows(waitingRows)
	}

	unfixed := map[int64]string{}
	for _, queued := range waiting {
		if strings.Contains(queued.payload, `"rerun":"resume"`) {
			if why := fixNotOnStand(queued.name); why != "" {
				unfixed[queued.id] = why
			}
		}
	}

	liveTickets := map[string]bool{}
	if liveRows, err := db.Query(`SELECT name FROM runs WHERE finished IS NULL AND started > ?
	                          UNION SELECT name FROM queue WHERE state='running'
	                            AND coalesce(run,'') = '' AND started > ?`,
		since, float64(time.Now().Add(-3*time.Minute).UnixNano())/1e9); err == nil {
		for liveRows.Next() {
			var ticket string
			if liveRows.Scan(&ticket) == nil {
				liveTickets[ticket] = true
			}
		}
		_ = liveRows.Err()
		closeRows(liveRows)
	}
	deployOK, _ := lastDeployClear()

	branchHeld := map[string]bool{}
	for _, candidate := range stands {
		branchHeld[candidate.Name] = leaseHeld("branch-" + candidate.Name)
	}

	deployLease := leaseHeld("deploy")
	releaseEndedStandLeases()
	mu.Unlock()
	free := map[string]bool{}
	for _, candidate := range stands {
		free[candidate.Name] = candidate.Starter != "" && float64(busy[candidate.Name]) < candidate.Slots && deployOK && !deployLease &&
			!held[candidate.Name] && !branchHeld[candidate.Name]
	}
	var id int64
	var name, payload, stand string
	for _, queued := range waiting {
		if why := unfixed[queued.id]; why != "" {
			noteSkip("sayHeldForFix", sayHeldForFix(queued.id, queued.name, why))
			continue
		}
		if liveTickets[queued.name] {
			continue
		}
		for _, candidate := range stands {
			if want := standOfPayload(stands, queued.payload); (want == "" || want == candidate.Name) && free[candidate.Name] {
				stand = candidate.Name
				break
			}
		}
		if stand != "" && strings.Contains(queued.payload, `"rerun":"resume"`) {
			if why := mergedFixNotLive(queued.name, conf); why != "" {
				noteSkip("sayHeldForFix", sayHeldForFix(queued.id, queued.name, why))
				stand = ""
				continue
			}
		}
		if stand != "" {
			id, name, payload = queued.id, queued.name, queued.payload
			break
		}
	}
	if stand == "" {
		return skipped("the row has no stand to release")
	}

	if strings.Contains(payload, `"rerun":"resume"`) {
		var done int
		mu.Lock()
		settleScan(db.QueryRow(`SELECT count(*) FROM runs WHERE name=? AND verdict IN ('PASS','FAIL')
		             AND finished > (SELECT requested FROM queue WHERE id=?)`, name, id).Scan(&done))
		if done > 0 {
			logExec(db.Exec(`UPDATE queue SET state='done', finished=? WHERE id=?`, nowWall(), id))
			mu.Unlock()
			log.Printf("ammit: queue row %d (%s) withdrawn: the ticket ended PASS/FAIL after it was queued", id, name)
			return nil
		}
		mu.Unlock()
	}
	chosen := standByName(stands, stand)
	asked := payload
	payload = placed(payload, chosen)
	ctx := map[string]string{"name": name, "payload": payload}
	for field, fieldValue := range conf["context"] {
		ctx[field] = fieldValue
	}
	for field, fieldValue := range chosen.Context {
		ctx[field] = fieldValue
	}
	ctx["starter"] = chosen.Starter

	mu.Lock()
	logExec(db.Exec(`UPDATE queue SET state='running', started=?, payload=? WHERE id=?`,
		float64(time.Now().UnixNano())/1e9, payload, id))
	mu.Unlock()
	outcome := queueStart(conf.str("actions", "on_start", "start_run"), conf, ctx)
	judge("queue", "", name, "stands."+stand+".slots", chosen.Slots, float64(busy[stand]+1), "started on "+stand, outcome)

	if !strings.Contains(outcome, `"run_id"`) &&
		(strings.Contains(outcome, "try again") || strings.Contains(outcome, "already running") ||
			standNotReached(outcome)) {
		mu.Lock()
		logExec(db.Exec(`UPDATE queue SET state='waiting', started=NULL, payload=? WHERE id=? AND coalesce(run,'') = ''`, asked, id))
		mu.Unlock()
		log.Printf("ammit: queue row %d (%s) held off on %s, waits again: %s", id, name, stand, outcome)
		held[stand] = true
		noteSkip("pumpQueueSkipping", pumpQueueSkipping(conf, held))
		return nil
	}
	if !strings.Contains(outcome, `"run_id"`) {
		mu.Lock()
		logExec(db.Exec(`UPDATE queue SET state='done', finished=? WHERE id=? AND coalesce(run,'') = ''`,
			nowWall(), id))

		refusal := fmt.Sprintf("queue row %d refused on %s: %.400s", id, stand, outcome)
		logExec(db.Exec(`UPDATE ticket_actions SET state='failed', closed=?, why=?
		         WHERE queue_id=? AND state='open'`, nowWall(), refusal, id))
		mu.Unlock()
		log.Printf("ammit: queue row %d (%s) refused on %s, closed: %s", id, name, stand, outcome)
	}
	return nil
}

func standNotReached(outcome string) bool {
	return strings.Contains(outcome, "curl: (6)") || strings.Contains(outcome, "curl: (7)")
}

func standOfPayload(stands []Stand, payload string) string {
	var p map[string]any
	if json.Unmarshal([]byte(payload), &p) != nil {
		return ""
	}
	if place, _ := p["place"].(string); standByName(stands, place).Name != "" {
		return place
	}
	if payloadTag, _ := p["where"].(string); payloadTag != "" {
		for _, candidate := range stands {
			if candidate.Tag == payloadTag {
				return candidate.Name
			}
		}
	}
	return ""
}

func standByName(stands []Stand, name string) Stand {
	for _, candidate := range stands {
		if candidate.Name == name {
			return candidate
		}
	}
	return Stand{}
}

func placed(payload string, stand Stand) string {
	var p map[string]any
	if json.Unmarshal([]byte(payload), &p) != nil || p == nil {
		return payload
	}
	p["place"] = stand.Name
	p["queued"] = true
	if stand.Tag != "" {
		p["where"] = stand.Tag
	}
	encoded, err := json.Marshal(p)
	if err != nil {
		return payload
	}
	return string(encoded)
}

func releaseEndedStandLeases() {
	leaseRows, err := db.Query(`SELECT name, holder FROM leases WHERE name ILIKE 'stand-%'`)
	if err != nil {
		log.Printf("ammit: stand leases could not be listed: %v", err)
		return
	}
	type lease struct{ name, holder string }
	var held []lease
	for leaseRows.Next() {
		var l lease
		if leaseRows.Scan(&l.name, &l.holder) == nil {
			held = append(held, l)
		}
	}
	_ = leaseRows.Err()
	closeRows(leaseRows)
	for _, lease := range held {
		ticket := strings.Fields(lease.holder)
		if len(ticket) == 0 {
			continue
		}
		var live int
		settleScan(db.QueryRow(`SELECT count(*) FROM runs WHERE name=? AND finished IS NULL`, ticket[0]).Scan(&live))
		if live == 0 {
			logExec(db.Exec(`DELETE FROM leases WHERE name=? AND holder=?`, lease.name, lease.holder))
			log.Printf("ammit: %s released - %s has no live run", lease.name, ticket[0])
		}
	}
}

func leaseHeld(name string) bool {
	var n int
	settleScan(db.QueryRow(`SELECT count(*) FROM leases WHERE name=? AND expires > ?`,
		name, float64(time.Now().UnixNano())/1e9).Scan(&n))
	return n > 0
}

func fixNotOnStand(ticket string) string {
	var action, cycle int64
	var state string
	if db.QueryRow(`SELECT a.id, c.id, c.state FROM ticket_actions a
	                  JOIN watchdog_cycles c ON c.id = a.cycle_id
	                 WHERE a.ticket=? AND a.state='open' AND a.kind=?
	                   AND c.state IN (?,?,?,?)`,
		ticket, actFix, wdFixing, wdCI, wdMerging, wdDeploying).Scan(&action, &cycle, &state) != nil {
		return ""
	}
	return fmt.Sprintf("fix action %d (watchdog cycle %d) is %s: its fix is not on the stand yet", action, cycle, state)
}

func mergedFixNotLive(ticket string, conf Config) string {
	merged := wdCycles(`merged_at IS NOT NULL AND root = (SELECT root FROM watchdog_drops
	                     WHERE name=? ORDER BY at DESC LIMIT 1)`, ticket)
	if len(merged) == 0 {
		return ""
	}
	last := merged[len(merged)-1]
	if why := chainNotLive(last, conf); why != "" {
		return fmt.Sprintf("a merged fix of its watchdog chain (up to cycle %d) is not live: %s", last.cycle, why)
	}
	mu.Lock()
	defer mu.Unlock()
	if deployClear, _ := lastDeployClear(); !deployClear || leaseHeld("deploy") {
		return "a deploy began while its watchdog chain was checked"
	}
	return ""
}

var heldForFixSaid = map[int64]string{}

func sayHeldForFix(id int64, name, why string) error {
	if heldForFixSaid[id] == why {
		return skipped("this row's wait was already said")
	}
	heldForFixSaid[id] = why
	log.Printf("ammit: queue row %d (%s) waits: %s", id, name, why)
	return nil
}
