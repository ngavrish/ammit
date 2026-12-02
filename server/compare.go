package main

import (
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"
)

const idleGap = 120

type cmpRow struct {
	Search, Read, Write, Test, Map, Cli, Other int64
	Calls                                      int64
	Turns                                      int64
	TokensIn, TokensOut                        int64
	USD                                        float64
	Wall, Idle                                 float64

	Refused map[string]int64

	firstAt, lastAt float64
	sawSpan         bool
}

func (r *cmpRow) refuse(rule string, n int64) {
	if r.Refused == nil {
		r.Refused = map[string]int64{}
	}
	r.Refused[rule] += n
}

type metricDef struct {
	key, head string
	get       func(*cmpRow) float64
	unit      string
}

var cmpMetrics = []metricDef{
	{"search", "search", func(r *cmpRow) float64 { return float64(r.Search) }, "count"},
	{"read", "read", func(r *cmpRow) float64 { return float64(r.Read) }, "count"},
	{"write", "write", func(r *cmpRow) float64 { return float64(r.Write) }, "count"},
	{"test", "test", func(r *cmpRow) float64 { return float64(r.Test) }, "count"},
	{"map", "map", func(r *cmpRow) float64 { return float64(r.Map) }, "count"},
	{"cli", "cli", func(r *cmpRow) float64 { return float64(r.Cli) }, "count"},
	{"other", "other", func(r *cmpRow) float64 { return float64(r.Other) }, "count"},
	{"calls", "calls", func(r *cmpRow) float64 { return float64(r.Calls) }, "count"},
	{"turns", "turns", func(r *cmpRow) float64 { return float64(r.Turns) }, "count"},
	{"tokens_in", "tok_in", func(r *cmpRow) float64 { return float64(r.TokensIn) }, "tokens"},
	{"tokens_out", "tok_out", func(r *cmpRow) float64 { return float64(r.TokensOut) }, "tokens"},
	{"usd", "usd", func(r *cmpRow) float64 { return r.USD }, "usd"},
	{"wall_seconds", "wall_s", func(r *cmpRow) float64 { return r.Wall }, "seconds"},
	{"idle_seconds", "idle_s", func(r *cmpRow) float64 { return r.Idle }, "seconds"},
}

func (r *cmpRow) addCall(kind string, n int64) {
	switch kind {
	case "search":
		r.Search += n
	case "read":
		r.Read += n
	case "write":
		r.Write += n
	case "test":
		r.Test += n
	case "map":
		r.Map += n
	case "cli":
		r.Cli += n
	default:
		r.Other += n
	}
	r.Calls += n
}

type runRef struct {
	Run      string  `json:"run"`
	Name     string  `json:"name"`
	Started  float64 `json:"started"`
	Finished float64 `json:"finished"`
	Verdict  string  `json:"verdict"`
	Found    bool    `json:"-"`
}

func resolveRun(want string) runRef {
	var r runRef
	var name, verdict any
	var finished any
	mu.Lock()
	defer mu.Unlock()
	err := db.QueryRow(`SELECT run, name, coalesce(started,0), finished, verdict
	                    FROM runs WHERE run=?`, want).
		Scan(&r.Run, &name, &r.Started, &finished, &verdict)
	if err != nil {
		err = db.QueryRow(`SELECT run, name, coalesce(started,0), finished, verdict
		                   FROM runs WHERE name=? ORDER BY started DESC LIMIT 1`, want).
			Scan(&r.Run, &name, &r.Started, &finished, &verdict)
	}
	if err != nil {
		return r
	}
	r.Found = true
	if runName, ok := name.(string); ok {
		r.Name = runName
	}
	if runVerdict, ok := verdict.(string); ok {
		r.Verdict = runVerdict
	}
	if finishedAt, ok := finished.(float64); ok {
		r.Finished = finishedAt
	}
	return r
}

func gather(run, by string) (map[string]*cmpRow, *cmpRow) {
	col := "phase"
	if by == "agent" {
		col = "agent"
	}
	byKey := map[string]*cmpRow{}
	rowFor := func(key string) *cmpRow {
		if existing, ok := byKey[key]; ok {
			return existing
		}
		fresh := &cmpRow{}
		byKey[key] = fresh
		return fresh
	}
	total := &cmpRow{}

	var billedIn, billedOut float64

	mu.Lock()
	defer mu.Unlock()

	scan(`SELECT coalesce(`+col+`,''), coalesce(kind,'other'), count(*)
	      FROM calls WHERE run=? GROUP BY 1,2`, []any{run}, func(get func(...any) bool) {
		var key, kind string
		var n int64
		if get(&key, &kind, &n) {
			rowFor(key).addCall(kind, n)
			total.addCall(kind, n)
		}
	})

	scan(`SELECT coalesce(`+col+`,''),
	      coalesce((payload->>'rule'),''), count(*)
	      FROM events WHERE run=? AND kind='call'
	      AND jnum(payload->'ok')=0 GROUP BY 1,2`, []any{run},
		func(get func(...any) bool) {
			var key, rule string
			var n int64
			if get(&key, &rule, &n) {
				rowFor(key).refuse(rule, n)
				total.refuse(rule, n)
			}
		})

	scan(`SELECT coalesce(`+col+`,''), count(*),
	      sum(coalesce(tokens_in,0)),
	      sum(greatest(coalesce(tokens_out,0), coalesce(out_est,0)))
	      FROM turns WHERE run=? GROUP BY 1`, []any{run}, func(get func(...any) bool) {
		var key string
		var n, in, out int64
		if get(&key, &n, &in, &out) {
			cmp := rowFor(key)
			cmp.Turns, cmp.TokensIn, cmp.TokensOut = n, in, out
			total.Turns += n
			total.TokensIn += in
			total.TokensOut += out
		}
	})

	scan(`SELECT coalesce(`+col+`,''),
	      sum(coalesce(jnum(payload->'usd'), 0)),
	      sum(coalesce(jnum(payload->'tokens_in'), 0)),
	      sum(coalesce(jnum(payload->'tokens_out'), 0))
	      FROM events WHERE run=? AND kind='spend' GROUP BY 1`, []any{run},
		func(get func(...any) bool) {
			var key string
			var usd, in, out float64
			if get(&key, &usd, &in, &out) {
				cmp := rowFor(key)
				cmp.USD += usd
				billedIn += in
				billedOut += out
				if cmp.TokensIn == 0 {
					cmp.TokensIn = int64(in)
				}
				if cmp.TokensOut == 0 {
					cmp.TokensOut = int64(out)
				}
			}
		})
	if total.TokensIn == 0 {
		total.TokensIn = int64(billedIn)
	}
	if total.TokensOut == 0 {
		total.TokensOut = int64(billedOut)
	}

	span := "phase_end"
	if by == "agent" {
		span = "session_end"
	}
	scan(`SELECT coalesce(`+col+`,''), sum(coalesce(jnum(payload->'seconds'), 0))
	      FROM events WHERE run=? AND kind=? GROUP BY 1`, []any{run, span},
		func(get func(...any) bool) {
			var key string
			var secs float64

			if get(&key, &secs) && secs > 0 {
				cmp := rowFor(key)
				cmp.Wall, cmp.sawSpan = secs, true
			}
		})

	scan(`SELECT g, sum(CASE WHEN gap > `+fmt.Sprint(idleGap)+` THEN gap ELSE 0 END),
	      min(at), max(at) FROM (
	        SELECT coalesce(`+col+`,'') AS g, at,
	               at - lag(at) OVER (PARTITION BY coalesce(`+col+`,'') ORDER BY at) AS gap
	        FROM events WHERE run=? AND coalesce(`+col+`,'') <> ''
	      ) AS gaps GROUP BY g`, []any{run}, func(get func(...any) bool) {
		var key string
		var idle, first, last float64
		if get(&key, &idle, &first, &last) {
			cmp := rowFor(key)
			cmp.Idle, cmp.firstAt, cmp.lastAt = idle, first, last
		}
	})

	for _, cmp := range byKey {
		if !cmp.sawSpan && cmp.lastAt > cmp.firstAt {
			cmp.Wall = cmp.lastAt - cmp.firstAt
		}
	}

	var started, finished, usd float64
	var lastEvent float64
	_ = db.QueryRow(`SELECT coalesce(started,0), coalesce(finished,0), coalesce(usd,0)
	                 FROM runs WHERE run=?`, run).Scan(&started, &finished, &usd)
	_ = db.QueryRow(`SELECT coalesce(max(at),0) FROM events WHERE run=?`, run).Scan(&lastEvent)
	total.USD = usd
	if finished == 0 {
		finished = lastEvent
	}
	if finished > started && started > 0 {
		total.Wall = finished - started
	}
	_ = db.QueryRow(`SELECT coalesce(sum(CASE WHEN gap > `+fmt.Sprint(idleGap)+`
	             THEN gap ELSE 0 END),0) FROM (
	               SELECT at - lag(at) OVER (ORDER BY at) AS gap
	               FROM events WHERE run=?) AS gaps`, run).Scan(&total.Idle)
	return byKey, total
}

func scan(query string, args []any, fn func(get func(...any) bool)) {
	queried, err := db.Query(query, args...)
	if err != nil {
		log.Printf("ammit: scan query failed: %v", err)
		return
	}
	defer func() { _ = queried.Close() }()
	for queried.Next() {
		fn(func(into ...any) bool { return queried.Scan(into...) == nil })
	}

	_ = queried.Err()
}

func published(m metricDef, r *cmpRow) float64 {
	switch m.unit {
	case "usd":
		return round(m.get(r), 4)
	case "seconds":
		return round(m.get(r), 1)
	}
	return float64(int64(m.get(r)))
}

func metricsJSON(r *cmpRow) map[string]any {
	metrics := map[string]any{"refused_by_rule": refusedJSON(r)}
	for _, metric := range cmpMetrics {
		shown := published(metric, r)
		if metric.unit == "usd" || metric.unit == "seconds" {
			metrics[metric.key] = shown
			continue
		}
		metrics[metric.key] = int64(shown)
	}
	return metrics
}

func refusedJSON(r *cmpRow) map[string]int64 {
	refused := map[string]int64{}
	for rule, count := range r.Refused {
		refused[rule] = count
	}
	return refused
}

func refusedLine(r *cmpRow) string {
	if len(r.Refused) == 0 {
		return ""
	}
	rules := make([]string, 0, len(r.Refused))
	for rule := range r.Refused {
		rules = append(rules, rule)
	}
	sort.Slice(rules, func(i, j int) bool {
		if r.Refused[rules[i]] != r.Refused[rules[j]] {
			return r.Refused[rules[i]] > r.Refused[rules[j]]
		}
		return rules[i] < rules[j]
	})
	rulesSaid := make([]string, 0, len(rules))
	for _, rule := range rules {
		label := rule
		if label == "" {
			label = "(none)"
		}
		rulesSaid = append(rulesSaid, fmt.Sprintf("%s=%d", label, r.Refused[rule]))
	}
	return strings.Join(rulesSaid, " ")
}

func deltaJSON(a, b *cmpRow) map[string]any {
	deltas := map[string]any{}
	for _, metric := range cmpMetrics {
		aValue, bValue := published(metric, a), published(metric, b)
		abs := round(bValue-aValue, 4)
		cell := map[string]any{"abs": abs, "pct": nil}
		if aValue != 0 {
			cell["pct"] = round(abs/aValue*100, 1)
		}
		deltas[metric.key] = cell
	}
	return deltas
}

func round(v float64, places int) float64 {
	scale := 1.0
	for place := 0; place < places; place++ {
		scale *= 10
	}
	return float64(int64(v*scale+sign(v)*0.5)) / scale
}

func sign(v float64) float64 {
	if v < 0 {
		return -1
	}
	return 1
}

func serveCompare(mux *http.ServeMux) {
	mux.HandleFunc("GET /compare", func(w http.ResponseWriter, r *http.Request) {
		wantA, wantB := r.URL.Query().Get("a"), r.URL.Query().Get("b")
		if wantA == "" || wantB == "" {
			writeJSON(w, http.StatusBadRequest,
				map[string]string{"error": "a and b are required: two runs, by id or by name"})
			return
		}
		groupBy := r.URL.Query().Get("by")
		if groupBy != "agent" {
			groupBy = "phase"
		}
		refA, refB := resolveRun(wantA), resolveRun(wantB)
		for want, ref := range map[string]runRef{wantA: refA, wantB: refB} {
			if !ref.Found {
				writeJSON(w, http.StatusNotFound,
					map[string]string{"error": "no run " + want})
				return
			}
		}
		rowsA, totalA := gather(refA.Run, groupBy)
		rowsB, totalB := gather(refB.Run, groupBy)

		keys := map[string]bool{}
		for groupKey := range rowsA {
			keys[groupKey] = true
		}
		for groupKey := range rowsB {
			keys[groupKey] = true
		}
		ordered := make([]string, 0, len(keys))
		for groupKey := range keys {
			ordered = append(ordered, groupKey)
		}
		sort.Strings(ordered)

		groups := []map[string]any{}
		for _, groupKey := range ordered {
			rowA, rowB := rowsA[groupKey], rowsB[groupKey]
			if rowA == nil {
				rowA = &cmpRow{}
			}
			if rowB == nil {
				rowB = &cmpRow{}
			}
			label := groupKey
			if label == "" {
				label = "(none)"
			}
			groups = append(groups, map[string]any{
				"key": label, "a": metricsJSON(rowA), "b": metricsJSON(rowB),
				"delta": deltaJSON(rowA, rowB),
			})
		}
		totals := map[string]any{
			"key": "TOTAL", "a": metricsJSON(totalA), "b": metricsJSON(totalB),
			"delta": deltaJSON(totalA, totalB),
		}
		if strings.Contains(r.Header.Get("Accept"), "text/plain") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = fmt.Fprint(w, compareTable(groupBy, refA, refB, ordered, rowsA, rowsB, totalA, totalB))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"by": groupBy, "a": refA, "b": refB, "rows": groups, "totals": totals,
			"idle_gap_seconds": idleGap,
		})
	})
}

func compareTable(by string, a, b runRef, keys []string,
	rowsA, rowsB map[string]*cmpRow, totalA, totalB *cmpRow) string {
	var s strings.Builder
	fmt.Fprintf(&s, "by %s   a=%s (%s)   b=%s (%s)\n", by,
		a.Run, orNone(a.Name), b.Run, orNone(b.Name))

	s.WriteString("% is b against a: \"new\" where a was zero, " +
		"which the JSON reports as a null pct\n\n")

	const label = 18
	header := strings.Repeat(" ", label) + "   "
	for _, metric := range cmpMetrics {
		header += fmt.Sprintf("%9s", metric.head)
	}
	s.WriteString(header + "\n")

	block := func(key string, ra, rb *cmpRow) {
		if ra == nil {
			ra = &cmpRow{}
		}
		if rb == nil {
			rb = &cmpRow{}
		}
		rowLabel := key
		if rowLabel == "" {
			rowLabel = "(none)"
		}

		if utf8.RuneCountInString(rowLabel) > label {
			rowLabel = string([]rune(rowLabel)[:label])
		}
		lines := []struct {
			tag string
			get func(m metricDef) string
		}{
			{"a", func(m metricDef) string { return cell(m, m.get(ra)) }},
			{"b", func(m metricDef) string { return cell(m, m.get(rb)) }},
			{"Δ", func(m metricDef) string {
				return signed(m, published(m, rb)-published(m, ra))
			}},
			{"%", func(m metricDef) string {
				return pctCell(published(m, ra), published(m, rb))
			}},
		}
		for lineIndex, tableLine := range lines {
			shown := ""
			if lineIndex == 0 {
				shown = rowLabel
			}
			tableRow := fmt.Sprintf("%-*s %-2s", label, shown, tableLine.tag)
			for _, metric := range cmpMetrics {
				tableRow += fmt.Sprintf("%9s", tableLine.get(metric))
			}
			s.WriteString(tableRow + "\n")
		}

		for _, side := range []struct {
			tag string
			row *cmpRow
		}{{"a", ra}, {"b", rb}} {
			if listed := refusedLine(side.row); listed != "" {
				s.WriteString(fmt.Sprintf("%-*s %-2s refused: %s\n",
					label, "", side.tag, listed))
			}
		}
	}
	for _, groupKey := range keys {
		block(groupKey, rowsA[groupKey], rowsB[groupKey])
	}
	s.WriteString(strings.Repeat("-", label+3+9*len(cmpMetrics)) + "\n")
	block("TOTAL", totalA, totalB)
	return s.String()
}

func orNone(s string) string {
	if s == "" {
		return "unnamed"
	}
	return s
}

func cell(m metricDef, v float64) string {
	switch m.unit {
	case "usd":
		return fmt.Sprintf("%.2f", v)
	case "seconds":
		return fmt.Sprintf("%.1f", v)
	case "tokens":
		return short(v)
	}
	return fmt.Sprintf("%.0f", v)
}

func signed(m metricDef, v float64) string {
	digits := cell(m, v)
	if allZero(digits) {
		return "0"
	}
	if v > 0 && !strings.HasPrefix(digits, "+") {
		return "+" + digits
	}
	return digits
}

func allZero(s string) bool {
	for _, char := range s {
		if char >= '1' && char <= '9' {
			return false
		}
	}
	return true
}

func pctCell(a, b float64) string {
	if a == 0 {
		if b == 0 {
			return "0"
		}
		return "new"
	}
	pct := (b - a) / a * 100
	if pct > 0 {
		return fmt.Sprintf("+%.1f", pct)
	}
	return fmt.Sprintf("%.1f", pct)
}

func short(v float64) string {
	neg := ""
	if v < 0 {
		neg, v = "-", -v
	}
	switch {
	case v >= 1_000_000:
		return fmt.Sprintf("%s%.1fM", neg, v/1_000_000)
	case v >= 10_000:
		return fmt.Sprintf("%s%.0fk", neg, v/1000)
	}
	return fmt.Sprintf("%s%.0f", neg, v)
}
