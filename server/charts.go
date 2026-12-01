package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

//go:embed panels.json
var panelSpec []byte

//go:embed lifetime.json
var lifetimeSpec []byte

//go:embed heal.json
var healSpec []byte

//go:embed model.json
var modelSpec []byte

type panel struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`

	Label string `json:"label,omitempty"`

	Top bool `json:"top,omitempty"`

	By []string `json:"by,omitempty"`

	Agg string `json:"agg,omitempty"`
	Acc string `json:"acc,omitempty"`

	Kinds   map[string]string `json:"kinds,omitempty"`
	About   string            `json:"about"`
	Unit    string            `json:"unit"`
	Height  int               `json:"height"`
	Queries []string          `json:"queries"`
	Hidden  bool              `json:"hidden,omitempty"`
	Custom  bool              `json:"custom,omitempty"`

	Scope string `json:"scope,omitempty"`

	Why string `json:"why,omitempty"`
}

type chartSpec struct {
	Sections string  `json:"sections,omitempty"`
	Panels   []panel `json:"panels"`
}

type localSpec struct {
	Hidden []string `json:"hidden"`
	Panels []panel  `json:"panels"`
}

var chartsLocalPath = filepath.Join(
	filepath.Dir(env("AMMIT_CONFIG", "/config/limits.yml")), "charts-local.json")

func localOf() localSpec {
	var l localSpec
	if localJSON, err := os.ReadFile(filepath.Clean(chartsLocalPath)); err == nil {
		_ = json.Unmarshal(localJSON, &l)
	}
	if l.Hidden == nil {
		l.Hidden = []string{}
	}
	if l.Panels == nil {
		l.Panels = []panel{}
	}
	return l
}

func readsOnly(q string) bool {
	upper := strings.ToUpper(strings.TrimSpace(q))
	return strings.HasPrefix(upper, "SELECT") || strings.HasPrefix(upper, "WITH")
}

func merged(page string) chartSpec {
	base := panelsOf()
	if pageSpec := pageOf(page); pageSpec != nil && pageSpec.AllTime {
		base = pageSpec.spec()
	}
	loc := localOf()
	away := map[string]bool{}
	for _, hidden := range loc.Hidden {
		away[hidden] = true
	}
	for index := range base.Panels {
		base.Panels[index].Hidden = away[base.Panels[index].Title]
	}
	for _, panel := range loc.Panels {
		if panel.Scope != page {
			continue
		}
		panel.Custom = true
		panel.Hidden = away[panel.Title]
		base.Panels = append(base.Panels, panel)
	}
	return base
}

func panelsOf() chartSpec {
	var s chartSpec
	_ = json.Unmarshal(panelSpec, &s)
	return s
}

func lifetimeOf() chartSpec {
	var s chartSpec
	_ = json.Unmarshal(lifetimeSpec, &s)
	return s
}

func healOf() chartSpec {
	var s chartSpec
	_ = json.Unmarshal(healSpec, &s)
	return s
}

func modelOf() chartSpec {
	var s chartSpec
	_ = json.Unmarshal(modelSpec, &s)
	return s
}

func specFor(r *http.Request) (chartSpec, string) {
	page := r.URL.Query().Get("scope")
	if pageSpec := pageOf(page); pageSpec == nil || !pageSpec.AllTime {
		page = ""
	}
	return merged(page), page
}

func window(r *http.Request) (from, to int64) {
	now := time.Now().UnixMilli()
	to = now
	from = now - 12*3600*1000

	if fromParam := r.URL.Query().Get("from"); fromParam != "" {
		if seconds, err := strconv.ParseFloat(fromParam, 64); err == nil {
			from = int64(seconds)
		}
	}
	if toParam := r.URL.Query().Get("to"); toParam != "" {
		if seconds, err := strconv.ParseFloat(toParam, 64); err == nil {
			to = int64(seconds)
		}
	}
	return from, to
}

func fill(sql string, from, to int64) string {
	sql = fillAnswers(sql)
	sql = strings.ReplaceAll(sql, "$__from", strconv.FormatInt(from, 10))
	return strings.ReplaceAll(sql, "$__to", strconv.FormatInt(to, 10))
}

var runScoped = []string{"events", "runs", "gates", "judgements", "calls", "turns", "suites", "heal_laps", "results"}

var runIDChars = regexp.MustCompile(`^[0-9a-zA-Z-]+$`)

func scope(sql, run string) string {
	if run == "" {
		return sql
	}

	var ids []string
	for _, runID := range strings.Split(run, ",") {
		runID = strings.TrimSpace(runID)
		if runID != "" && runIDChars.MatchString(runID) {
			ids = append(ids, "'"+runID+"'")
		}
	}
	if len(ids) == 0 {
		ids = []string{"''"}
	}
	idList := strings.Join(ids, ",")
	scopedTables := make([]string, 0, len(runScoped))
	for _, table := range runScoped {
		where := fmt.Sprintf("run IN (%s)", idList)
		if table == "events" {

			where += fmt.Sprintf(" OR (run = '' AND kind = 'learning' AND payload->>'ticket' IN (SELECT name FROM public.runs WHERE run IN (%s)))", idList)
		}
		scopedTables = append(scopedTables, fmt.Sprintf("%s AS (SELECT * FROM public.%s WHERE %s)", table, table, where))
	}
	return "WITH " + strings.Join(scopedTables, ",\n     ") + "\n" + sql
}

const _QUERY_DEADLINE = 60 * time.Second

func rows(parent context.Context, query string) map[string]any {
	ctx, cancel := context.WithTimeout(parent, _QUERY_DEADLINE)
	defer cancel()

	var cols []string
	table := [][]any{}
	err := readOnly(ctx, query, func(rs *sql.Rows) error {
		cols, _ = rs.Columns()
		types := columnTypes(rs)
		for rs.Next() {
			cells, err := scanCells(rs, types)
			if err != nil {
				continue
			}
			table = append(table, cells)
			if len(table) >= 20000 {
				break
			}
		}
		_ = rs.Err()
		return nil
	})
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return map[string]any{"columns": cols, "rows": table}
}

func serveCharts(mux *http.ServeMux) {
	mux.HandleFunc("GET /charts/panels", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		spec, _ := specFor(r)
		logEncode(json.NewEncoder(w).Encode(spec))
	})

	mux.HandleFunc("GET /charts/local", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		logEncode(json.NewEncoder(w).Encode(localOf()))
	})

	mux.HandleFunc("POST /charts/local", func(w http.ResponseWriter, r *http.Request) {
		var l localSpec
		if err := json.NewDecoder(r.Body).Decode(&l); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, panel := range l.Panels {
			if strings.TrimSpace(panel.Title) == "" {
				http.Error(w, "a panel needs a title", http.StatusBadRequest)
				return
			}

			if len(panel.Queries) == 0 && panel.Kind != "row" {
				http.Error(w, "a panel needs a query", http.StatusBadRequest)
				return
			}
			for _, query := range panel.Queries {
				if !readsOnly(query) {
					http.Error(w, "a chart only reads: the query must start with SELECT or WITH",
						http.StatusBadRequest)
					return
				}
			}
		}
		layout, _ := json.MarshalIndent(l, "", " ")
		if err := os.WriteFile(chartsLocalPath, append(layout, '\n'), 0o600); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /charts/data", func(w http.ResponseWriter, r *http.Request) {
		idx, err := strconv.Atoi(r.URL.Query().Get("panel"))
		spec, page := specFor(r)
		if err != nil || idx < 0 || idx >= len(spec.Panels) {
			http.Error(w, "no such panel", http.StatusNotFound)
			return
		}
		from, until := window(r)
		if page != "" {
			from, until = 0, time.Now().UnixMilli()+86400000
		}
		var series []any
		run := r.URL.Query().Get("run")
		for _, query := range spec.Panels[idx].Queries {
			series = append(series, rows(r.Context(), scope(fill(query, from, until), run)))
		}
		w.Header().Set("Content-Type", "application/json")
		logEncode(json.NewEncoder(w).Encode(map[string]any{
			"panel": spec.Panels[idx], "from": from, "to": until, "series": series,
		}))
	})

	mux.HandleFunc("GET /charts/runs", func(w http.ResponseWriter, r *http.Request) {
		where := []string{"1=1"}
		var args []any
		filters := r.URL.Query()
		if runName := strings.TrimSpace(filters.Get("name")); runName != "" {
			where = append(where, "coalesce(name,'') ILIKE ?")
			args = append(args, "%"+runName+"%")
		}
		for _, filter := range []struct{ param, col, op string }{
			{"started_from", "started", ">="},
			{"started_to", "started", "<="},
			{"finished_from", "finished", ">="},
			{"finished_to", "finished", "<="},
		} {
			param := strings.TrimSpace(filters.Get(filter.param))
			if param == "" {
				continue
			}
			bound, err := strconv.ParseFloat(param, 64)
			if err != nil {
				continue
			}

			where = append(where, fmt.Sprintf("%s IS NOT NULL AND %s %s ?",
				filter.col, filter.col, filter.op))
			args = append(args, bound)
		}
		mu.Lock()
		runRows, err := db.Query(`SELECT run, coalesce(name,''), started,
		                     coalesce(finished,0), coalesce(verdict,''),
		                     coalesce(usd,0), coalesce(turns,0)
		                     FROM runs WHERE `+strings.Join(where, " AND ")+`
		                     ORDER BY started DESC NULLS LAST LIMIT 500`, args...)
		type row struct {
			Run      string  `json:"run"`
			Name     string  `json:"name"`
			Started  float64 `json:"started"`
			Finished float64 `json:"finished"`
			Verdict  string  `json:"verdict"`
			USD      float64 `json:"usd"`
			Turns    int     `json:"turns"`
		}
		runs := []row{}
		if err == nil {
			for runRows.Next() {
				var x row
				if runRows.Scan(&x.Run, &x.Name, &x.Started, &x.Finished, &x.Verdict,
					&x.USD, &x.Turns) == nil {
					runs = append(runs, x)
				}
			}
			_ = runRows.Err()
			closeRows(runRows)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		logEncode(json.NewEncoder(w).Encode(runs))
	})

	page := func(w http.ResponseWriter, r *http.Request) {
		active := "runs"
		for _, page := range pages {
			if strings.HasPrefix(r.URL.Path, page.Path) {
				active = page.Key
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		logWrite(fmt.Fprint(w, chartsPageHTML(active)))
	}
	for _, chartPage := range pages {
		mux.HandleFunc("GET "+chartPage.Path, page)
	}
	mux.HandleFunc("GET /ammit/runs/{id}", page)
	mux.HandleFunc("GET /ammit/learning", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ammit/heal", http.StatusFound) })

	for from, target := range map[string]string{
		"/charts": "/ammit/runs", "/ammit": "/ammit/runs",
	} {
		where := target
		mux.HandleFunc("GET "+from, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, where, http.StatusFound)
		})
	}
}
