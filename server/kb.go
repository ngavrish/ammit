package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const kbSchema = `
CREATE TABLE IF NOT EXISTS kb (
    project    TEXT NOT NULL,
    topic      TEXT NOT NULL,
    kind       TEXT NOT NULL,
    body       TEXT NOT NULL,
    learned_by TEXT,
    at         double precision NOT NULL,
    stale      bigint NOT NULL DEFAULT 0,
    stale_why  TEXT,
    stale_by   TEXT,
    stale_at   double precision,
    PRIMARY KEY (project, topic)
);`

var kbKinds = map[string]bool{"feature_switch": true, "environment": true,
	"dependency": true, "simulator": true}

var kbSimulatorFields = []string{"dependency", "simulator", "start", "admin", "probe", "covers", "citations"}

func kbBodyProblem(kind string, body map[string]any) string {
	switch kind {
	case "simulator":
		for _, field := range kbSimulatorFields {
			fieldValue, ok := body[field]
			if !ok || fieldValue == nil || fieldValue == "" {
				return "a simulator needs " + strings.Join(kbSimulatorFields, ", ") + "; missing " + field
			}
			if list, isList := fieldValue.([]any); isList && len(list) == 0 {
				return "a simulator needs " + strings.Join(kbSimulatorFields, ", ") + "; " + field + " is empty"
			}
		}
	case "dependency":
		envs, _ := body["environments"].(map[string]any)
		if len(envs) == 0 {
			return "a dependency needs environments: {env: {kind: real|simulator|unavailable}}"
		}
		for env, envBody := range envs {
			envMap, _ := envBody.(map[string]any)
			switch envMap["kind"] {
			case "real", "unavailable":
			case "simulator":
				if simulator, _ := envMap["simulator"].(string); simulator == "" {
					return "dependency on " + env + ": kind simulator names no simulator"
				}
			default:
				return "dependency on " + env + ": kind must be real, simulator or unavailable"
			}
		}
		if citations, _ := body["citations"].([]any); len(citations) == 0 {
			return "a dependency needs citations"
		}
	}
	return ""
}

type kbEntry struct {
	Project   string          `json:"project"`
	Topic     string          `json:"topic"`
	Kind      string          `json:"kind"`
	Body      json.RawMessage `json:"body"`
	LearnedBy string          `json:"learned_by,omitempty"`
	At        float64         `json:"at,omitempty"`
	Stale     bool            `json:"stale"`
	StaleWhy  string          `json:"stale_why,omitempty"`
	StaleBy   string          `json:"stale_by,omitempty"`
	StaleAt   float64         `json:"stale_at,omitempty"`
}

func kbNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func putKB(db *DB, mu *sync.Mutex, w http.ResponseWriter, r *http.Request) {
	var in kbEntry
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not json"})
		return
	}
	in.Project, in.Topic = strings.TrimSpace(in.Project), strings.TrimSpace(in.Topic)
	in.Kind = strings.TrimSpace(strings.ToLower(in.Kind))
	if in.Project == "" || in.Topic == "" || !kbKinds[in.Kind] {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "need project, topic and kind (feature_switch, environment, dependency or simulator)"})
		return
	}
	var probe map[string]any
	if json.Unmarshal(in.Body, &probe) != nil || len(probe) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be a JSON object"})
		return
	}
	if why := kbBodyProblem(in.Kind, probe); why != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": why})
		return
	}
	savedAt := kbNow()

	kbDocument := kbDoc{Project: in.Project, Topic: "entry:" + in.Topic, Kind: in.Kind,
		Text: kbEntryText(in), Cite: kbEntryCite(in), LearnedBy: in.LearnedBy}
	emb := embedKBDoc(r.Context(), kbDocument)
	mu.Lock()
	defer mu.Unlock()
	_, err := db.ExecContext(r.Context(), `
		INSERT INTO kb (project, topic, kind, body, learned_by, at, stale, stale_why, stale_by, stale_at)
		VALUES (?, ?, ?, ?, ?, ?, 0, NULL, NULL, NULL)
		ON CONFLICT (project, topic) DO UPDATE SET kind = excluded.kind, body = excluded.body,
			learned_by = excluded.learned_by, at = excluded.at,
			stale = 0, stale_why = NULL, stale_by = NULL, stale_at = NULL`,
		in.Project, in.Topic, in.Kind, string(in.Body), in.LearnedBy, savedAt)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	_, embedded, derr := storeKBDoc(r.Context(), kbDocument, emb)
	if derr != nil {
		log.Printf("ammit: kb entry %s/%s not indexed for /kb/ask: %v", in.Project, in.Topic, derr)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "project": in.Project, "topic": in.Topic, "at": savedAt,
		"indexed": derr == nil, "embedded": embedded})
}

func staleKB(db *DB, mu *sync.Mutex, w http.ResponseWriter, r *http.Request) {
	var in struct {
		Project string `json:"project"`
		Topic   string `json:"topic"`
		Why     string `json:"why"`
		Run     string `json:"run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Project == "" || in.Topic == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "need project and topic"})
		return
	}
	mu.Lock()
	defer mu.Unlock()
	staled, err := db.ExecContext(r.Context(), `
		UPDATE kb SET stale = 1, stale_why = ?, stale_by = ?, stale_at = ?
		WHERE project = ? AND topic = ?`, in.Why, in.Run, kbNow(), in.Project, in.Topic)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	staledCount, _ := staled.RowsAffected()

	staledCount += staleKBDoc(r.Context(), in.Project, in.Topic, in.Why)
	staledCount += staleKBDoc(r.Context(), in.Project, "entry:"+in.Topic, in.Why)
	if staledCount == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such entry"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func getKB(db *DB, mu *sync.Mutex, w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	project := strings.TrimSpace(query.Get("project"))
	if project == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "need project"})
		return
	}
	topic, kind := strings.TrimSpace(query.Get("topic")), strings.TrimSpace(query.Get("kind"))
	mu.Lock()
	matchedEntries := []kbEntry{}

	err := kbEach(r.Context(), func(rows *sql.Rows) {
		var e kbEntry
		var body string
		var stale int
		if rows.Scan(&e.Project, &e.Topic, &e.Kind, &body, &e.LearnedBy, &e.At, &stale,
			&e.StaleWhy, &e.StaleBy, &e.StaleAt) == nil {
			e.Body, e.Stale = json.RawMessage(body), stale != 0
			matchedEntries = append(matchedEntries, e)
		}
	}, `SELECT project, topic, kind, body, coalesce(learned_by, ''), at, stale,
		       coalesce(stale_why, ''), coalesce(stale_by, ''), coalesce(stale_at, 0)
		FROM kb WHERE project = ? AND (? = '' OR topic = ?) AND (? = '' OR kind = ?)
		ORDER BY kind, topic`, project, topic, topic, kind, kind)
	mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project": project, "entries": matchedEntries})
}

func forgetKB(db *DB, mu *sync.Mutex, w http.ResponseWriter, r *http.Request) {
	var in struct {
		Project string `json:"project"`
		Topic   string `json:"topic"`
		Why     string `json:"why"`
		Run     string `json:"run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Project == "" || in.Topic == "" || in.Why == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "need project, topic and why"})
		return
	}
	mu.Lock()
	defer mu.Unlock()
	txn, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer func() { _ = txn.Rollback() }()
	var n int64
	deleted, err := txn.ExecContext(r.Context(), `DELETE FROM kb WHERE project = ? AND topic = ?`, in.Project, in.Topic)
	if err == nil {
		entriesDeleted, _ := deleted.RowsAffected()
		n += entriesDeleted
	}
	for _, topic := range []string{in.Topic, "entry:" + in.Topic} {
		docs := `SELECT id FROM kb_docs WHERE project = ? AND topic = ?`
		for _, deleteQuery := range []string{
			`DELETE FROM kb_chunks WHERE doc IN (` + docs + `)`,
		} {
			if _, err := txn.ExecContext(r.Context(), deleteQuery, in.Project, topic); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
		}
		deleted, err := txn.ExecContext(r.Context(), `DELETE FROM kb_docs WHERE project = ? AND topic = ?`, in.Project, topic)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		docsDeleted, _ := deleted.RowsAffected()
		n += docsDeleted
	}
	if err := txn.Commit(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	log.Printf("kb: forgot %q in %s (%d row(s)) by %s: %s", in.Topic, in.Project, n, in.Run, in.Why)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": n})
}
