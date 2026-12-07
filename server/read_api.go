package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ngavrish/ammit/adapters/statestore"
)

const (
	readLimitDefault = 5000
	readLimitMax     = 20000
	lineageMaxHops   = 64
	pathMaxDepth     = 4
)

var pathSegment = regexp.MustCompile(`^[A-Za-z0-9_]{1,40}$`)

type badRequest struct{ reason string }

func (b badRequest) Error() string { return b.reason }

func refuse(format string, binds ...any) error {
	return badRequest{fmt.Sprintf(format, binds...)}
}

func writeFailure(w http.ResponseWriter, err error) {
	var bad badRequest
	if errors.As(err, &bad) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": bad.reason})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

func checkParams(asked url.Values, allowed ...string) error {
	names := make([]string, 0, len(asked))
	for label := range asked {
		names = append(names, label)
	}
	sort.Strings(names)
	for _, label := range names {
		if !slices.Contains(allowed, label) {
			return refuse("unknown parameter %q", label)
		}
	}
	return nil
}

func listParam(asked url.Values, label string) []string {
	var out []string
	for _, given := range asked[label] {
		for _, piece := range strings.Split(given, ",") {
			if piece = strings.TrimSpace(piece); piece != "" {
				out = append(out, piece)
			}
		}
	}
	return out
}

func branchParam(asked url.Values) ([]string, bool) {
	raws, ok := asked["branch"]
	if !ok {
		return nil, false
	}
	var out []string
	for _, given := range raws {
		for _, piece := range strings.Split(given, ",") {
			out = append(out, strings.TrimSpace(piece))
		}
	}
	return out, true
}

func flagParam(asked url.Values, label string) (bool, error) {
	switch asked.Get(label) {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	}
	return false, refuse("%s takes 1 or 0", label)
}

func floatParam(asked url.Values, label string) (float64, bool, error) {
	given := asked.Get(label)
	if given == "" {
		return 0, false, nil
	}
	number, err := strconv.ParseFloat(given, 64)
	if err != nil {
		return 0, false, refuse("%s is not a number", label)
	}
	return number, true, nil
}

func limitParam(asked url.Values, fallback, ceiling int) (int, error) {
	given := asked.Get("limit")
	if given == "" {
		return fallback, nil
	}
	limit, err := strconv.Atoi(given)
	if err != nil || limit < 1 {
		return 0, refuse("limit is not a positive whole number")
	}
	return min(limit, ceiling), nil
}

func orderParam(asked url.Values) (string, error) {
	switch asked.Get("order") {
	case "", "at":
		return "at, id", nil
	case "-at":
		return "at DESC, id DESC", nil
	case "id":
		return "id", nil
	case "-id":
		return "id DESC", nil
	}
	return "", refuse("order takes at, -at, id or -id")
}

func likePrefix(prefix string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(prefix)
	return escaped + "%"
}

type filter struct {
	clauses []string
	binds   []any
}

func (f *filter) add(clause string, binds ...any) {
	f.clauses = append(f.clauses, clause)
	f.binds = append(f.binds, binds...)
}

func (f *filter) in(expr string, values []string) {
	if len(values) > 0 {
		members := make([]any, len(values))
		for index, member := range values {
			members[index] = member
		}
		f.add(expr+" IN ("+strings.TrimSuffix(strings.Repeat("?,", len(values)), ",")+")", members...)
	}
}

func (f *filter) sql() string {
	if len(f.clauses) == 0 {
		return "1=1"
	}
	return strings.Join(f.clauses, " AND ")
}

func (f *filter) bound() []any {
	return append([]any{}, f.binds...)
}

func parsePath(spec string) ([]string, error) {
	segments := strings.Split(strings.TrimPrefix(spec, "payload."), ".")
	if len(segments) > pathMaxDepth {
		return nil, refuse("payload path %q is deeper than %d", spec, pathMaxDepth)
	}
	for _, segment := range segments {
		if !pathSegment.MatchString(segment) {
			return nil, refuse("payload path %q: each segment is [A-Za-z0-9_]{1,40}", spec)
		}
	}
	return segments, nil
}

func payloadText(segments []string) string {
	if statestore.Embedded {
		path := `'$."` + strings.Join(segments, `"."`) + `"'`
		return `(CASE json_type(payload, ` + path + `) WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST(json_extract(payload, ` + path + `) AS TEXT) END)`
	}
	var b strings.Builder
	b.WriteString("(payload")
	for index, segment := range segments {
		if index == len(segments)-1 {
			b.WriteString("->>'" + segment + "'")
		} else {
			b.WriteString("->'" + segment + "'")
		}
	}
	b.WriteString(")")
	return b.String()
}

func payloadJSON(segments []string) string {
	if len(segments) == 0 {
		return "payload"
	}
	if statestore.Embedded {
		path := `'$."` + strings.Join(segments, `"."`) + `"'`
		return `(CASE json_type(payload, ` + path + `) WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE json_quote(json_extract(payload, ` + path + `)) END)`
	}
	var b strings.Builder
	b.WriteString("(payload")
	for _, segment := range segments {
		b.WriteString("->'" + segment + "'")
	}
	b.WriteString(")")
	return b.String()
}

type readColumn struct {
	name  string
	expr  string
	typed bool
}

func (c readColumn) selected() string {
	return c.expr + ` AS "` + c.name + `"`
}

func columnNamed(columns []readColumn, label string) (readColumn, bool) {
	for _, known := range columns {
		if known.name == label {
			return known, true
		}
	}
	return readColumn{}, false
}

func pickColumns(names []string, pick func(string) (readColumn, error)) ([]readColumn, error) {
	picked := make([]readColumn, 0, len(names))
	taken := map[string]bool{}
	for _, label := range names {
		if taken[label] {
			continue
		}
		taken[label] = true
		chosen, err := pick(label)
		if err != nil {
			return nil, err
		}
		picked = append(picked, chosen)
	}
	return picked, nil
}

func selectList(columns []readColumn) (string, map[string]bool) {
	pieces := make([]string, len(columns))
	typed := map[string]bool{}
	for index, chosen := range columns {
		pieces[index] = chosen.selected()
		if chosen.typed {
			typed[chosen.name] = true
		}
	}
	return strings.Join(pieces, ", "), typed
}

func positions(count int) string {
	pieces := make([]string, count)
	for index := range pieces {
		pieces[index] = strconv.Itoa(index + 1)
	}
	return strings.Join(pieces, ", ")
}

func distinctOrder(asked url.Values, columns []readColumn) (string, error) {
	if order := asked.Get("order"); order != "" {
		label, direction := strings.TrimPrefix(order, "-"), ""
		if strings.HasPrefix(order, "-") {
			direction = " DESC"
		}
		if label != "at" && label != "id" {
			return "", refuse("order takes at, -at, id or -id")
		}
		for index, chosen := range columns {
			if chosen.name == label {
				return strconv.Itoa(index+1) + direction, nil
			}
		}
		return "", refuse("with distinct=1, order=%s needs %s in fields", order, label)
	}
	for index, chosen := range columns {
		if chosen.name == "at" {
			return strconv.Itoa(index + 1), nil
		}
	}
	return positions(len(columns)), nil
}

func jsonValue(cell any) any {
	var given []byte
	switch typed := cell.(type) {
	case nil:
		return nil
	case []byte:
		given = typed
	case string:
		given = []byte(typed)
	default:
		return cell
	}
	decoder := json.NewDecoder(bytes.NewReader(given))
	decoder.UseNumber()
	var decoded any
	if decoder.Decode(&decoded) != nil {
		return string(given)
	}
	return decoded
}

func queryRows(parent context.Context, query string, binds []any, limit int,
	typed map[string]bool) ([]map[string]any, bool, error) {
	ctx, cancel := context.WithTimeout(parent, _QUERY_DEADLINE)
	defer cancel()
	matched, err := readDB.QueryContext(ctx, query+" LIMIT ?", append(append([]any{}, binds...), limit+1)...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = matched.Close() }()
	cols, err := matched.Columns()
	if err != nil {
		return nil, false, err
	}
	types := columnTypes(matched)
	records := []map[string]any{}
	truncated := false
	for matched.Next() {
		if len(records) == limit {
			truncated = true
			break
		}
		cells := make([]any, len(cols))
		holders := make([]any, len(cols))
		for index := range cells {
			holders[index] = &cells[index]
		}
		if err := matched.Scan(holders...); err != nil {
			return nil, false, err
		}
		record := make(map[string]any, len(cols))
		for index, label := range cols {
			if typed[label] {
				record[label] = jsonValue(cells[index])
			} else {
				record[label] = sqlCell(cells[index], types[index])
			}
		}
		records = append(records, record)
	}
	return records, truncated, matched.Err()
}

func writeRows(w http.ResponseWriter, r *http.Request, query string, binds []any, limit int,
	typed map[string]bool) {
	records, truncated, err := queryRows(r.Context(), query, binds, limit, typed)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": records, "truncated": truncated})
}

type lineageHop struct {
	Run       string `json:"run"`
	Replayed  bool   `json:"replayed"`
	FromPhase string `json:"from_phase"`
	SourceRun string `json:"source_run"`
	Via       string `json:"via"`
}

func replayOfRun(ctx context.Context, run string) (bool, string, string, error) {
	var source, from string
	err := readDB.QueryRowContext(ctx, `SELECT coalesce((payload->>'source_run'),''),
	        coalesce((payload->>'from_phase'),'')
	        FROM events WHERE run = ? AND kind = 'replay' ORDER BY at DESC, id DESC LIMIT 1`, run).
		Scan(&source, &from)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", "", nil
	}
	if err != nil {
		return false, "", "", err
	}
	return true, source, from, nil
}

func hopOf(ctx context.Context, run, via string) (lineageHop, error) {
	replayed, source, from, err := replayOfRun(ctx, run)
	if err != nil {
		return lineageHop{}, err
	}
	return lineageHop{Run: run, Replayed: replayed, FromPhase: from, SourceRun: source, Via: via}, nil
}

func runIDs(ctx context.Context, query string, binds ...any) ([]string, error) {
	matched, err := readDB.QueryContext(ctx, query, binds...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = matched.Close() }()
	var ids []string
	for matched.Next() {
		var id sql.NullString
		if err := matched.Scan(&id); err != nil {
			return nil, err
		}
		if id.String != "" {
			ids = append(ids, id.String)
		}
	}
	return ids, matched.Err()
}

func lineageOf(parent context.Context, run, fallback string) ([]lineageHop, error) {
	ctx, cancel := context.WithTimeout(parent, _QUERY_DEADLINE)
	defer cancel()
	chain := []lineageHop{}
	visited := map[string]bool{}
	current, via := run, "start"
	for current != "" && !visited[current] && len(chain) < lineageMaxHops {
		visited[current] = true
		hop, err := hopOf(ctx, current, via)
		if err != nil {
			return nil, err
		}
		chain = append(chain, hop)
		if !hop.Replayed {
			break
		}
		if hop.SourceRun != "" {
			current, via = hop.SourceRun, "source"
			continue
		}
		switch fallback {
		case "previous":
			previous, err := runIDs(ctx, `SELECT r.run FROM runs r, runs s
			        WHERE s.run = ? AND r.name = s.name AND r.started < s.started
			        ORDER BY r.started DESC LIMIT 1`, current)
			if err != nil {
				return nil, err
			}
			current, via = "", "previous"
			if len(previous) > 0 {
				current = previous[0]
			}
			continue
		case "window":
			window, err := runIDs(ctx, `SELECT r.run FROM runs r, runs s
			        WHERE s.run = ? AND r.name = s.name AND r.started <= s.started
			          AND r.started >= (SELECT max(f.started) FROM runs f
			                             WHERE f.name = s.name AND f.started <= s.started
			                               AND NOT EXISTS (SELECT 1 FROM events e
			                                               WHERE e.run = f.run AND e.kind = 'replay'))
			        ORDER BY r.started DESC`, current)
			if err != nil {
				return nil, err
			}
			for _, member := range window {
				if visited[member] || len(chain) >= lineageMaxHops {
					continue
				}
				visited[member] = true
				hop, err := hopOf(ctx, member, "window")
				if err != nil {
					return nil, err
				}
				chain = append(chain, hop)
			}
		}
		break
	}
	return chain, nil
}

func lineageFallback(given string) (string, error) {
	switch given {
	case "", "source":
		return "source", nil
	case "window", "previous":
		return given, nil
	}
	return "", refuse("fallback takes source, window or previous")
}

func runsOf(ctx context.Context, asked url.Values) ([]string, error) {
	runs := listParam(asked, "run")
	mode := asked.Get("lineage")
	if mode == "" || mode == "none" {
		return runs, nil
	}
	if mode != "source" && mode != "window" && mode != "previous" {
		return nil, refuse("lineage takes none, source, window or previous")
	}
	if len(runs) != 1 {
		return nil, refuse("lineage expands exactly one run")
	}
	chain, err := lineageOf(ctx, runs[0], mode)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(chain))
	for index, hop := range chain {
		ids[index] = hop.Run
	}
	return ids, nil
}

func getLineage(w http.ResponseWriter, r *http.Request) {
	asked := r.URL.Query()
	if err := checkParams(asked, "fallback"); err != nil {
		writeFailure(w, err)
		return
	}
	fallback, err := lineageFallback(asked.Get("fallback"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	run := r.PathValue("run")
	chain, err := lineageOf(r.Context(), run, fallback)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run, "fallback": fallback, "chain": chain})
}

var eventColumns = []readColumn{
	{name: "id", expr: "id"},
	{name: "at", expr: "at"},
	{name: "kind", expr: "kind"},
	{name: "run", expr: "run"},
	{name: "phase", expr: "coalesce(phase,'')"},
	{name: "session", expr: "session"},
	{name: "agent", expr: "agent"},
	{name: "branch", expr: "coalesce(branch,'')"},
}

var eventDefaultFields = []string{"id", "at", "kind", "run", "phase", "session", "agent", "branch", "payload"}

var eventParams = []string{"run", "id", "lineage", "kind", "phase", "branch", "session", "agent",
	"since", "until", "has", "missing", "fields", "distinct", "latest", "count_by", "order", "limit"}

func eventField(label string) (readColumn, error) {
	if known, ok := columnNamed(eventColumns, label); ok {
		return known, nil
	}
	if label == "payload" {
		return readColumn{name: label, expr: payloadJSON(nil), typed: true}, nil
	}
	if strings.HasPrefix(label, "payload.") {
		segments, err := parsePath(label)
		if err != nil {
			return readColumn{}, err
		}
		return readColumn{name: label, expr: payloadJSON(segments), typed: true}, nil
	}
	return readColumn{}, refuse("unknown field %q", label)
}

func eventGroup(label string) (readColumn, error) {
	if known, ok := columnNamed(eventColumns, label); ok {
		return known, nil
	}
	if strings.HasPrefix(label, "payload.") {
		segments, err := parsePath(label)
		if err != nil {
			return readColumn{}, err
		}
		return readColumn{name: label, expr: payloadText(segments)}, nil
	}
	return readColumn{}, refuse("unknown field %q", label)
}

func eventFilter(ctx context.Context, asked url.Values) (*filter, error) {
	var payloadParams []string
	names := make([]string, 0, len(asked))
	for label := range asked {
		names = append(names, label)
	}
	sort.Strings(names)
	for _, label := range names {
		switch {
		case strings.HasPrefix(label, "p."):
			payloadParams = append(payloadParams, label)
		case !slices.Contains(eventParams, label):
			return nil, refuse("unknown parameter %q", label)
		}
	}
	runs, err := runsOf(ctx, asked)
	if err != nil {
		return nil, err
	}
	idParams := listParam(asked, "id")
	ids := make([]any, 0, len(idParams))
	for _, given := range idParams {
		id, err := strconv.ParseInt(given, 10, 64)
		if err != nil {
			return nil, refuse("id %q is not a whole number", given)
		}
		ids = append(ids, id)
	}
	if len(runs) == 0 && len(ids) == 0 {
		return nil, refuse("run or id is required")
	}
	where := &filter{}
	where.in("run", runs)
	if len(ids) > 0 {
		where.add("id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+")", ids...)
	}
	where.in("kind", listParam(asked, "kind"))
	where.in("phase", listParam(asked, "phase"))
	if branches, ok := branchParam(asked); ok {
		where.in("coalesce(branch,'')", branches)
	}
	where.in("session", listParam(asked, "session"))
	where.in("agent", listParam(asked, "agent"))
	for _, bound := range []struct{ name, op string }{{"since", ">="}, {"until", "<="}} {
		instant, ok, err := floatParam(asked, bound.name)
		if err != nil {
			return nil, err
		}
		if ok {
			where.add("at "+bound.op+" ?", instant)
		}
	}
	for _, label := range payloadParams {
		segments, err := parsePath(strings.TrimPrefix(label, "p."))
		if err != nil {
			return nil, err
		}
		where.in("coalesce("+payloadText(segments)+",'')", asked[label])
	}
	for _, spec := range listParam(asked, "has") {
		segments, err := parsePath(spec)
		if err != nil {
			return nil, err
		}
		where.add("coalesce(" + payloadText(segments) + ",'') <> ''")
	}
	for _, spec := range listParam(asked, "missing") {
		segments, err := parsePath(spec)
		if err != nil {
			return nil, err
		}
		where.add(payloadText(segments) + " IS NULL")
	}
	return where, nil
}

func getEvents(w http.ResponseWriter, r *http.Request) {
	asked := r.URL.Query()
	where, err := eventFilter(r.Context(), asked)
	if err != nil {
		writeFailure(w, err)
		return
	}
	limit, err := limitParam(asked, readLimitDefault, readLimitMax)
	if err != nil {
		writeFailure(w, err)
		return
	}
	distinct, err := flagParam(asked, "distinct")
	if err != nil {
		writeFailure(w, err)
		return
	}
	whereSQL, binds := where.sql(), where.bound()
	if latest := listParam(asked, "latest"); len(latest) > 0 {
		groups, err := pickColumns(latest, eventGroup)
		if err != nil {
			writeFailure(w, err)
			return
		}
		exprs := make([]string, len(groups))
		for index, group := range groups {
			exprs[index] = group.expr
		}
		whereSQL = "(" + whereSQL + ") AND id IN (SELECT max(id) FROM events WHERE " + whereSQL +
			" GROUP BY " + strings.Join(exprs, ", ") + ")"
		binds = append(binds, where.bound()...)
	}
	if countBy := listParam(asked, "count_by"); len(countBy) > 0 {
		if asked.Has("fields") || distinct || asked.Has("order") {
			writeFailure(w, refuse("count_by takes no fields, distinct or order"))
			return
		}
		groups, err := pickColumns(countBy, eventGroup)
		if err != nil {
			writeFailure(w, err)
			return
		}
		list, _ := selectList(groups)
		writeRows(w, r, "SELECT "+list+", count(*) AS n FROM events WHERE "+whereSQL+
			" GROUP BY "+positions(len(groups))+" ORDER BY "+positions(len(groups)), binds, limit, nil)
		return
	}
	fieldNames := listParam(asked, "fields")
	if len(fieldNames) == 0 {
		fieldNames = eventDefaultFields
	}
	fields, err := pickColumns(fieldNames, eventField)
	if err != nil {
		writeFailure(w, err)
		return
	}
	list, typed := selectList(fields)
	lead := "SELECT "
	var order string
	if distinct {
		lead = "SELECT DISTINCT "
		order, err = distinctOrder(asked, fields)
	} else {
		order, err = orderParam(asked)
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeRows(w, r, lead+list+" FROM events WHERE "+whereSQL+" ORDER BY "+order, binds, limit, typed)
}

func getDocumentList(w http.ResponseWriter, r *http.Request) {
	asked := r.URL.Query()
	if err := checkParams(asked, "run", "lineage", "name", "kind", "kind_prefix", "latest", "order", "limit"); err != nil {
		writeFailure(w, err)
		return
	}
	runs, err := runsOf(r.Context(), asked)
	if err != nil {
		writeFailure(w, err)
		return
	}
	names, kinds, prefix := listParam(asked, "name"), listParam(asked, "kind"), asked.Get("kind_prefix")
	if len(runs) == 0 && len(names) == 0 && len(kinds) == 0 && prefix == "" {
		writeFailure(w, refuse("run, name or kind is required"))
		return
	}
	latest, err := flagParam(asked, "latest")
	if err != nil {
		writeFailure(w, err)
		return
	}
	order, err := orderParam(asked)
	if err != nil {
		writeFailure(w, err)
		return
	}
	limit, err := limitParam(asked, readLimitDefault, readLimitMax)
	if err != nil {
		writeFailure(w, err)
		return
	}
	where := &filter{}
	where.in("run", runs)
	if len(names) > 0 {
		byName := &filter{}
		byName.in("name", names)
		where.add("run IN (SELECT run FROM runs WHERE "+byName.sql()+")", byName.binds...)
	}
	where.in("kind", kinds)
	if prefix != "" {
		where.add(`kind LIKE ? ESCAPE '\'`, likePrefix(prefix))
	}
	whereSQL, binds := where.sql(), where.bound()
	if latest {
		whereSQL = "(" + whereSQL + ") AND id IN (SELECT max(id) FROM documents WHERE " + whereSQL +
			" GROUP BY run, kind)"
		binds = append(binds, where.bound()...)
	}
	writeRows(w, r, `SELECT id, at, run, kind, coalesce(phase,'') AS phase, bytes
	         FROM documents WHERE `+whereSQL+" ORDER BY "+order, binds, limit, nil)
}

var resultColumns = func() []readColumn {
	names := []string{"run", "phase", "branch", "feature", "suite", "file", "name", "classname", "status",
		"message", "text", "seconds", "product_commit", "observed_at", "event_id", "idx"}
	columns := make([]readColumn, len(names))
	for index, label := range names {
		columns[index] = readColumn{name: label, expr: label}
	}
	return columns
}()

func getResults(w http.ResponseWriter, r *http.Request) {
	asked := r.URL.Query()
	if err := checkParams(asked, "run", "lineage", "branch", "phase", "status", "since", "fields", "distinct", "limit"); err != nil {
		writeFailure(w, err)
		return
	}
	runs, err := runsOf(r.Context(), asked)
	if err != nil {
		writeFailure(w, err)
		return
	}
	if len(runs) == 0 {
		writeFailure(w, refuse("run is required"))
		return
	}
	distinct, err := flagParam(asked, "distinct")
	if err != nil {
		writeFailure(w, err)
		return
	}
	limit, err := limitParam(asked, readLimitDefault, readLimitMax)
	if err != nil {
		writeFailure(w, err)
		return
	}
	since, hasSince, err := floatParam(asked, "since")
	if err != nil {
		writeFailure(w, err)
		return
	}
	fields := resultColumns
	if names := listParam(asked, "fields"); len(names) > 0 {
		fields, err = pickColumns(names, func(label string) (readColumn, error) {
			if known, ok := columnNamed(resultColumns, label); ok {
				return known, nil
			}
			return readColumn{}, refuse("unknown field %q", label)
		})
		if err != nil {
			writeFailure(w, err)
			return
		}
	}
	where := &filter{}
	where.in("run", runs)
	if branches, ok := branchParam(asked); ok {
		where.in("branch", branches)
	}
	where.in("phase", listParam(asked, "phase"))
	where.in("status", listParam(asked, "status"))
	if hasSince {
		where.add("observed_at >= ?", since)
	}
	list, _ := selectList(fields)
	lead, order := "SELECT ", "observed_at, event_id, idx"
	if distinct {
		lead, order = "SELECT DISTINCT ", positions(len(fields))
	}
	writeRows(w, r, lead+list+" FROM results WHERE "+where.sql()+" ORDER BY "+order, where.bound(), limit, nil)
}

func getSuites(w http.ResponseWriter, r *http.Request) {
	asked := r.URL.Query()
	if err := checkParams(asked, "run", "limit"); err != nil {
		writeFailure(w, err)
		return
	}
	runs := listParam(asked, "run")
	if len(runs) == 0 {
		writeFailure(w, refuse("run is required"))
		return
	}
	limit, err := limitParam(asked, readLimitDefault, readLimitMax)
	if err != nil {
		writeFailure(w, err)
		return
	}
	where := &filter{}
	where.in("run", runs)
	writeRows(w, r, `SELECT at, branch, verdict, total, passed, failed, reason
	         FROM suites WHERE `+where.sql()+" ORDER BY at, event_id", where.bound(), limit, nil)
}

func getPhases(w http.ResponseWriter, r *http.Request) {
	asked := r.URL.Query()
	if err := checkParams(asked, "run", "by", "kinds", "limit"); err != nil {
		writeFailure(w, err)
		return
	}
	runs := listParam(asked, "run")
	if len(runs) == 0 {
		writeFailure(w, refuse("run is required"))
		return
	}
	byBranch := false
	switch strings.Join(listParam(asked, "by"), ",") {
	case "", "phase":
	case "phase,branch":
		byBranch = true
	default:
		writeFailure(w, refuse("by takes phase or phase,branch"))
		return
	}
	limit, err := limitParam(asked, readLimitDefault, readLimitMax)
	if err != nil {
		writeFailure(w, err)
		return
	}
	where := &filter{}
	where.in("run", runs)
	where.add("coalesce(phase,'') <> ''")
	where.add("kind NOT IN ('sample','netprobe')")
	where.in("kind", listParam(asked, "kinds"))
	group, gateBranch := "run, phase", ""
	if byBranch {
		group, gateBranch = "run, phase, branch", " AND coalesce(g.branch,'') = e.branch"
	}
	writeRows(w, r, `SELECT `+group+`, min(at) AS first_at, max(at) AS last_at,
	         sum(CASE WHEN kind = 'phase_start' THEN 1 ELSE 0 END) AS starts,
	         sum(CASE WHEN kind = 'phase_end' THEN 1 ELSE 0 END) AS ends,
	         (SELECT g.verdict FROM gates g WHERE g.run = e.run AND g.phase = e.phase`+gateBranch+`
	           ORDER BY g.id DESC LIMIT 1) AS verdict
	         FROM (SELECT run, phase, coalesce(branch,'') AS branch, kind, at
	               FROM events WHERE `+where.sql()+`) e
	         GROUP BY `+group+` ORDER BY run, first_at`, where.bound(), limit, nil)
}

var requestGroups = []string{"phase", "branch", "agent", "wait"}

func getRequestStats(w http.ResponseWriter, r *http.Request) {
	asked := r.URL.Query()
	if err := checkParams(asked, "run", "by", "closed", "limit"); err != nil {
		writeFailure(w, err)
		return
	}
	runs := listParam(asked, "run")
	if len(runs) == 0 {
		writeFailure(w, refuse("run is required"))
		return
	}
	var by []string
	for _, label := range listParam(asked, "by") {
		if !slices.Contains(requestGroups, label) {
			writeFailure(w, refuse("by takes a subset of phase, branch, agent, wait"))
			return
		}
		if !slices.Contains(by, label) {
			by = append(by, label)
		}
	}
	closed, err := flagParam(asked, "closed")
	if err != nil {
		writeFailure(w, err)
		return
	}
	limit, err := limitParam(asked, readLimitDefault, readLimitMax)
	if err != nil {
		writeFailure(w, err)
		return
	}
	where := &filter{}
	where.add("kind = 'request_end'")
	where.in("run", runs)
	if !closed {
		where.add("coalesce((payload->>'error'),'') NOT ILIKE 'closed by ammit%'")
	}
	lead, group := "", ""
	if len(by) > 0 {
		lead = strings.Join(by, ", ") + ", "
		group = " GROUP BY " + strings.Join(by, ", ")
	}
	writeRows(w, r, `SELECT `+lead+`count(*) AS times, round(sum(s)/60, 1) AS minutes,
	         round(avg(s), 1) AS mean, round(max(s), 1) AS "max"
	         FROM (SELECT coalesce(phase,'') AS phase, coalesce(branch,'') AS branch,
	                      coalesce(agent,'') AS agent,
	                      coalesce(nullif((payload->>'wait'),''),'(unknown)') AS wait,
	                      jnum(payload->'seconds') AS s
	               FROM events WHERE `+where.sql()+`) x`+group+` ORDER BY minutes DESC`,
		where.bound(), limit, nil)
}

func serveReadAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /events", getEvents)
	mux.HandleFunc("GET /runs/{run}/lineage", getLineage)
	mux.HandleFunc("GET /documents/list", getDocumentList)
	mux.HandleFunc("GET /results", getResults)
	mux.HandleFunc("GET /suites", getSuites)
	mux.HandleFunc("GET /phases", getPhases)
	mux.HandleFunc("GET /requests/stats", getRequestStats)
}

func getRuns(w http.ResponseWriter, r *http.Request) {
	asked := r.URL.Query()
	if err := checkParams(asked, "name", "run", "prefix", "mode", "finished", "limit", "order", "reached"); err != nil {
		writeFailure(w, err)
		return
	}
	finished, err := flagParam(asked, "finished")
	if err != nil {
		writeFailure(w, err)
		return
	}
	limit, err := limitParam(asked, 50, 5000)
	if err != nil {
		writeFailure(w, err)
		return
	}
	direction := "DESC"
	switch asked.Get("order") {
	case "", "desc":
	case "asc":
		direction = "ASC"
	default:
		writeFailure(w, refuse("order takes asc or desc"))
		return
	}
	lead := &filter{}
	reached := ""
	if phase := asked.Get("reached"); phase != "" {
		reached = `,
		        CASE WHEN EXISTS (SELECT 1 FROM events e WHERE e.run = r.run AND e.kind = 'phase_start'
		                          AND e.phase = ?) THEN 1 ELSE 0 END AS reached`
		lead.binds = append(lead.binds, phase)
	}
	where := &filter{}
	where.in("r.name", listParam(asked, "name"))
	where.in("r.run", listParam(asked, "run"))
	if prefix := asked.Get("prefix"); prefix != "" {
		where.add(`r.run LIKE ? ESCAPE '\'`, likePrefix(prefix))
	}
	where.in("coalesce(nullif((SELECT f.mode FROM flows f WHERE f.run = r.run), ''), (SELECT s.payload->'tags'->>'mode' FROM events s WHERE s.run = r.run AND s.kind = 'run_start' ORDER BY s.id LIMIT 1))", listParam(asked, "mode"))
	if finished {
		where.add("r.finished IS NOT NULL")
	}
	rows2json(w, `SELECT r.*, `+spentExpr+` AS usd,
	                (SELECT e.phase FROM events e
	                  WHERE e.run = r.run AND e.phase IS NOT NULL AND e.phase <> ''
	                  ORDER BY e.at DESC LIMIT 1) AS phase,
	                (SELECT `+whereOf("e.payload")+` FROM events e
	                  WHERE e.run = r.run AND e.kind = 'run_start'
	                  ORDER BY e.at LIMIT 1) AS "where",
	                CASE WHEN r.finished IS NOT NULL THEN 'finished'
	                     WHEN EXISTS (SELECT 1 FROM ticket_actions a WHERE a.kind = 'stop'
	                                  AND a.run = r.run AND a.state = 'open') THEN 'closing'
	                     ELSE 'running' END AS state,
	                coalesce(nullif((SELECT f.mode FROM flows f WHERE f.run = r.run), ''), (SELECT s.payload->'tags'->>'mode' FROM events s WHERE s.run = r.run AND s.kind = 'run_start' ORDER BY s.id LIMIT 1)) AS mode,
	                (SELECT coalesce((e.payload->>'source_run'),'') FROM events e
	                  WHERE e.run = r.run AND e.kind = 'replay'
	                  ORDER BY e.at DESC, e.id DESC LIMIT 1) AS source_run,
	                (SELECT coalesce((e.payload->>'from_phase'),'') FROM events e
	                  WHERE e.run = r.run AND e.kind = 'replay'
	                  ORDER BY e.at DESC, e.id DESC LIMIT 1) AS from_phase,
	                CASE WHEN EXISTS (SELECT 1 FROM events e WHERE e.run = r.run AND e.kind = 'replay')
	                     THEN 1 ELSE 0 END AS replayed`+reached+`
	              FROM runs r
	              WHERE `+where.sql()+`
	              ORDER BY r.started `+direction+` NULLS LAST LIMIT ?`,
		append(append(lead.bound(), where.bound()...), limit)...)
}
