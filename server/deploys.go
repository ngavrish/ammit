package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

var deployStates = map[string]bool{
	"running": true, "success": true, "failure": true, "cancelled": true,
	"yielded": true,
}

type deployIn struct {
	Run    string `json:"run"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Shas   string `json:"shas"`
}

func putDeploy(db *DB, mu *sync.Mutex, w http.ResponseWriter, r *http.Request) {
	var in deployIn
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not json"})
		return
	}
	status := strings.TrimSpace(strings.ToLower(in.Status))
	if !deployStates[status] {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "status is running, success, failure, cancelled or yielded"})
		return
	}
	mu.Lock()
	_, err := db.ExecContext(r.Context(),
		`INSERT INTO deploys (at, run, status, detail, shas) VALUES (?,?,?,?,?)`,
		float64(time.Now().UnixNano())/1e9, in.Run, status, in.Detail, in.Shas)
	mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": status})
}

func getDeploy(db *DB, mu *sync.Mutex, w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	deployRow := db.QueryRowContext(r.Context(),
		`SELECT at, run, status, detail, shas FROM deploys ORDER BY at DESC LIMIT 1`)
	var at float64
	var run, status, detail, shas sql.NullString
	err := deployRow.Scan(&at, &run, &status, &detail, &shas)
	mu.Unlock()
	if err == sql.ErrNoRows {

		writeJSON(w, http.StatusOK, map[string]any{
			"known": false, "clear": true,
			"why": "no deploy has reported here yet"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	age := time.Since(time.Unix(int64(at), 0)).Seconds()
	clear, why := deployClear(status.String, age)
	writeJSON(w, http.StatusOK, map[string]any{
		"known": true, "clear": clear, "why": why,
		"at": at, "run": run.String, "status": status.String,
		"detail": detail.String, "shas": shas.String,
		"age_seconds": age,
	})
}

const yieldHold = 120.0

func deployClear(status string, age float64) (bool, string) {
	switch status {
	case "running":
		return false, "a deploy is running: the stack is being replaced"
	case "failure":
		return false, "the last deploy failed: the containers and the " +
			"catalog on disk may be from different commits"
	case "cancelled":
		return false, "the last deploy was cancelled partway"
	case "yielded":
		if age < yieldHold {
			return false, "a deploy is waiting for the live run to end: a run " +
				"started now would make it stand aside again"
		}
	}
	return true, ""
}

func lastDeployClear() (bool, string) {
	var at float64
	var status string
	if db.QueryRow(`SELECT at, status FROM deploys ORDER BY at DESC LIMIT 1`).
		Scan(&at, &status) != nil {
		return true, ""
	}
	return deployClear(status, time.Since(time.Unix(int64(at), 0)).Seconds())
}
