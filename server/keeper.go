package main

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

func keepTick(conf Config) error {
	tickets := conf.str("watchdog", "keep", "")
	if strings.TrimSpace(tickets) == "" || handsOff(conf) {
		return skipped("watchdog.keep lists no ticket, or the watchdog is off")
	}
	every, ok := conf.num("watchdog", "keep_every")
	if !ok || every <= 0 {
		every = 900
	}
	if last, known := wdMeta("keep_at"); known && wdNow()-last < every {
		return skipped("the keeper ran less than keep_every ago")
	}
	wdPutMeta("keep_at", wdNow())
	list := strings.Split(tickets, ",")
	if strings.TrimSpace(tickets) == "all" {
		list = recentTickets()
	}
	for _, ticket := range list {
		if ticket = strings.TrimSpace(ticket); ticket != "" {
			noteSkip("keepOne "+ticket, keepOne(ticket, conf))
		}
	}
	return nil
}

func recentTickets() []string {
	mu.Lock()
	defer mu.Unlock()
	nameRows, err := db.Query(`SELECT DISTINCT name FROM runs WHERE started > ?
	                       AND name ~ '^[A-Z].*-[0-9]' AND name NOT ILIKE 'WD-%'
	                       AND name NOT ILIKE 'ADHOC-%'`, wdNow()-2*86400)
	if err != nil {
		return nil
	}
	defer func() { logClose(nameRows.Close()) }()
	var out []string
	for nameRows.Next() {
		var n string
		if nameRows.Scan(&n) == nil {
			out = append(out, n)
		}
	}
	_ = nameRows.Err()
	return out
}

func keepOne(ticket string, conf Config) error {
	mu.Lock()
	var busy int
	settleScan(db.QueryRow(`SELECT (SELECT count(*) FROM runs WHERE name=? AND finished IS NULL)
	                  + (SELECT count(*) FROM queue WHERE name=? AND state IN ('waiting','running'))`,
		ticket, ticket).Scan(&busy))
	var run, verdict, summary string
	settleScan(db.QueryRow(`SELECT run, coalesce(verdict,''), coalesce(summary,'') FROM runs
	             WHERE name=? AND finished IS NOT NULL ORDER BY started DESC LIMIT 1`,
		ticket).Scan(&run, &verdict, &summary))
	mu.Unlock()
	if busy > 0 || run == "" {
		return skipped("the ticket is running or queued, or has no ended run")
	}

	if back := poolBack(run); back > wdNow() {
		return skipped("every account is spent until " + time.Unix(int64(back), 0).Format("15:04"))
	}
	if hosts := outageHostsDown(run); len(hosts) > 0 {
		return skipped("its hosts still do not answer: " + strings.Join(hosts, ", "))
	}
	switch {
	case verdict == "PASS" || verdict == "FAIL" || verdict == "PARTIAL":
		return skipped("the run ended " + verdict + ", which is a verdict, not a drop")
	case strings.Contains(summary, "waits for a person's approval"):
		return skipped("its report waits for a person's approval")
	}
	facts, err := readRunFacts(run)
	if err != nil {
		return fmt.Errorf("its record could not be read: %w", err)
	}
	if facts.runEnd && facts.verdict == "BLOCKED" && dataGapsOnly(summary) {
		return skipped("the run ended BLOCKED on data gaps only: no resume changes a stand's data")
	}
	if facts.verdict == "BLOCKED" && reportNotified(facts) {
		return skipped("its report is already published and held for a person's approval")
	}

	if _, byHand := stoppedByHand(facts); byHand {
		return skipped("a person stopped it")
	}
	if _, halted := wdMeta("halted:" + run); halted {
		return skipped("the watchdog halted its chain on no new evidence; it is left for a person")
	}

	mu.Lock()
	holder := openActionOf(db, ticket, false)
	mu.Unlock()
	if holder != nil {
		noteSkip("sayHeldOnce", sayHeldOnce("keeper", ticket, holder))
		return nil
	}
	phase := resumeFrom(facts)
	if handToFixer(ticket, facts, phase, conf) {
		return skipped("the watchdog fix takes the ticket over; it says so itself")
	}
	if haltUnresumableReportRules(ticket, facts, phase, conf) {
		return skipped("reportrules ended BLOCKED; resuming from reportrules is halted for a person")
	}
	payloadMap := map[string]any{"key": ticket, "rerun": "resume", "source_run": run}
	if facts.mode != "" {
		payloadMap["mode"] = facts.mode
	}
	if phase != "" {
		payloadMap["from_phase"] = phase
	}
	for field, fieldValue := range runParams(run) {
		payloadMap[field] = fieldValue
	}
	payload, _ := json.Marshal(payloadMap)

	if refusedResumes(ticket, run) >= 3 {
		noteSkip("alertRefusedOnce", alertRefusedOnce(ticket, run, conf))
		return nil
	}

	queueID, holder := queueUnderAction(ticket, "keeper", run, string(payload))
	if queueID == 0 {
		noteSkip("sayHeldOnce", sayHeldOnce("keeper", ticket, holder))
		return nil
	}
	note := fmt.Sprintf("keeper: %s was lying since run %s ended %s; resume queued from %s (queue %d)",
		ticket, shortRun(run), orDash(verdict), orDash(phase), queueID)
	store(event{"kind": "keeper", "run": run, "text": note})
	log.Printf("ammit: %s", note)
	return nil
}

func reportNotified(facts *runFacts) bool {
	if facts == nil || !facts.runEnd {
		return false
	}
	return facts.rec["publish"].succeeded() && facts.rec["notifying"].succeeded()
}

func blockedKey(summary, phase string) string {
	normalized := evidenceNoise.ReplaceAllString(strings.ToLower(summary), "#")
	return strings.Join(strings.Fields(normalized), " ") + " @ " + orDash(phase)
}

func haltUnresumableReportRules(ticket string, facts *runFacts, phase string, conf Config) bool {
	if facts.verdict != "BLOCKED" || phase != "reportrules" || !facts.runEnd {
		return false
	}
	reportRecord := facts.rec["reportrules"]
	if reportRecord == nil || (reportRecord.verdict() != "red" && reportRecord.verdict() != "blocked") {
		return false
	}
	if _, halted := wdMeta("halted:" + facts.run); halted {
		return true
	}
	drop, _ := classifyDrop(facts, conf)
	if drop != nil && !networkRefused(drop) {
		root, _ := rootOf(facts.run)
		limit, capped := watchdogCap(conf)
		if capped && watchdogFixEnabled(conf) && float64(spentCycles(root, drop.phase)) < limit {
			wdSetMeta("escalated:"+facts.run, wdNow())
			drop.evidence = append(drop.evidence,
				"keeper refused a bare reportrules resume for "+facts.run+" and opened a watchdog fix instead")
			recordDrop(drop, root)
			judge("run", facts.run, ticket, "keeper.escalate", 1, 1, "watchdog", phase)
			escalatedMessage := fmt.Sprintf("keeper: %s ended BLOCKED at reportrules (%s); handed to watchdog instead of resuming from reportrules",
				ticket, shortRun(facts.run))
			store(event{"kind": "keeper", "run": facts.run, "text": escalatedMessage})
			log.Printf("ammit: %s", escalatedMessage)
			startCycle(drop, root, conf, limit)
			return true
		}
	}
	wdSetMeta("halted:"+facts.run, wdNow())
	haltMessage := fmt.Sprintf("keeper: %s ended BLOCKED at reportrules (%s); resuming from reportrules cannot recover upstream failures without a fix - left for a person",
		ticket, shortRun(facts.run))
	judge("run", facts.run, ticket, "keeper.halt", 1, 1, "notify",
		notifyCycle(conf, facts.run, ticket, "REPORT-BLOCKED", haltMessage))
	store(event{"kind": "keeper", "run": facts.run, "text": haltMessage})
	log.Printf("ammit: %s", haltMessage)
	return true
}

func handToFixer(ticket string, f *runFacts, phase string, conf Config) bool {
	if f.verdict != "BLOCKED" {
		return false
	}
	var prev, verdict string
	mu.Lock()
	settleScan(db.QueryRow(`SELECT run, coalesce(verdict,'') FROM runs
	             WHERE name=? AND finished IS NOT NULL AND run<>? AND started < ?
	             ORDER BY started DESC LIMIT 1`, ticket, f.run, f.started).Scan(&prev, &verdict))
	mu.Unlock()
	if prev == "" || strings.ToUpper(verdict) != "BLOCKED" {
		return false
	}
	prevFacts, err := readRunFacts(prev)
	if err != nil {
		return false
	}
	blocked := blockedKey(f.summary, phase)
	if blocked != blockedKey(prevFacts.summary, resumeFrom(prevFacts)) {
		return false
	}
	if _, done := wdMeta("escalated:" + f.run); done {
		return true
	}

	if dataGapsOnly(f.summary) {
		wdSetMeta("escalated:"+f.run, wdNow())
		note := fmt.Sprintf("keeper: %s ended BLOCKED twice on data gaps only (%s, then %s: %q); "+
			"no resume and no fix changes a stand's data - left for a person", ticket,
			shortRun(prev), shortRun(f.run), f.summary)
		ctx := map[string]string{"run": f.run, "name": ticket, "verdict": "DATA-GAPS",
			"summary": note}
		for field, fieldValue := range contextOf(conf, f.run) {
			if ctx[field] == "" {
				ctx[field] = fieldValue
			}
		}
		judge("run", f.run, ticket, "keeper.escalate", 2, 2, "notify", act("notify", conf, ctx))
		store(event{"kind": "keeper", "run": f.run, "text": note})
		return true
	}
	drop, why := classifyDrop(f, conf)
	if drop == nil {
		log.Printf("ammit: keeper: %s blocked twice the same way, and the watchdog would not call %s "+
			"a drop (%s); resumed as before", ticket, shortRun(f.run), why)
		return false
	}

	if networkRefused(drop) {
		return false
	}
	wdSetMeta("escalated:"+f.run, wdNow())
	note := fmt.Sprintf("keeper: %s ended BLOCKED twice in a row the same way (%s, then %s: %q); "+
		"handed to the watchdog as a fix instead of another resume", ticket, shortRun(prev),
		shortRun(f.run), blocked)
	limit, capped := watchdogCap(conf)
	if !capped || !watchdogFixEnabled(conf) {
		note += " - but the fixer is off (loops.laps_watchdog unset or watchdog.fix_mode off); left for a person"
		judge("run", f.run, ticket, "keeper.escalate", 2, 2, "notify", note)
		store(event{"kind": "keeper", "run": f.run, "text": note})
		log.Printf("ammit: %s", note)
		return true
	}
	drop.evidence = append(drop.evidence, fmt.Sprintf(
		"the keeper saw the same BLOCKED on consecutive runs %s and %s: %s", prev, f.run, blocked))
	root, _ := rootOf(f.run)
	recordDrop(drop, root)
	judge("run", f.run, ticket, "keeper.escalate", 2, 2, "watchdog", blocked)
	store(event{"kind": "keeper", "run": f.run, "text": note})
	log.Printf("ammit: %s", note)
	startCycle(drop, root, conf, limit)
	return true
}

func refusedResumes(ticket, run string) int {
	mu.Lock()
	defer mu.Unlock()
	var n int
	settleScan(db.QueryRow(`SELECT count(*) FROM ticket_actions WHERE ticket=? AND run=? AND owner='keeper'
	               AND kind='resume' AND state='failed'
	               AND opened > coalesce((SELECT max(opened) FROM ticket_actions WHERE ticket=?
	                 AND run=? AND owner='keeper' AND kind='resume' AND state='done'), 0)`,
		ticket, run, ticket, run).Scan(&n))
	return n
}

func alertRefusedOnce(ticket, run string, conf Config) error {
	refusedKey := "refused:" + run
	if _, alerted := wdMeta(refusedKey); alerted {
		return skipped("this run's refusal was already alerted")
	}
	wdSetMeta(refusedKey, wdNow())
	var why string
	mu.Lock()
	settleScan(db.QueryRow(`SELECT coalesce(why,'') FROM ticket_actions WHERE ticket=? AND run=? AND owner='keeper'
	               AND kind='resume' AND state='failed' ORDER BY opened DESC LIMIT 1`, ticket, run).Scan(&why))
	mu.Unlock()
	note := fmt.Sprintf("keeper: %s cannot be resumed - the last three resumes of run %s were refused "+
		"without becoming a run; the keeper stops asking until a run of it starts. Last refusal: %s",
		ticket, shortRun(run), why)
	ctx := map[string]string{"run": run, "name": ticket, "verdict": "RESUME-REFUSED", "summary": note}
	for field, fieldValue := range contextOf(conf, run) {
		if ctx[field] == "" {
			ctx[field] = fieldValue
		}
	}
	judge("run", run, ticket, "keeper.refused", 3, 3, "notify", act("notify", conf, ctx))
	store(event{"kind": "keeper", "run": run, "text": note})
	log.Printf("ammit: %s", note)
	return nil
}
