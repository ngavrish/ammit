package ammit

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

var (
	endpoint = envOr("AMMIT_URL", "http://ammit:8099")
	enabled  = os.Getenv("AMMIT_DISABLE") != "1"
	client   = &http.Client{Timeout: 3 * time.Second}
	quiet    sync.Once
)

func envOr(key, fallback string) string {
	if envValue := os.Getenv(key); envValue != "" {
		return envValue
	}
	return fallback
}

func Endpoint(url string) { endpoint = url }

func Send(kind string, fields map[string]any) {
	if !enabled {
		// why: the client is switched off
		return
	}
	payload := map[string]any{"kind": kind, "at": float64(time.Now().UnixNano()) / 1e9}
	for field, fieldValue := range fields {
		payload[field] = fieldValue
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		log.Printf("ammit client: cannot encode %s: %v", kind, err)
		return
	}
	go func() {
		resp, err := client.Post(endpoint+"/events", "application/json", bytes.NewReader(encoded))
		if err != nil {
			quiet.Do(func() { println("ammit: not reporting:", err.Error()) })
			return
		}
		resp.Body.Close()
	}()
}

func encode(kind string, fields map[string]any) []byte {
	payload := map[string]any{"kind": kind,
		"at": float64(time.Now().UnixNano()) / 1e9}
	for field, fieldValue := range fields {
		payload[field] = fieldValue
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		log.Printf("ammit client: cannot encode %s: %v", kind, err)
		return nil
	}
	return encoded
}

func SendAndWait(kind string, fields map[string]any) {
	if !enabled {
		// why: the client is switched off
		return
	}
	encoded := encode(kind, fields)
	if encoded == nil {
		// why: encode returned nothing to send
		return
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Post(endpoint+"/events", "application/json",
		bytes.NewReader(encoded))
	if err == nil {
		resp.Body.Close()
	}
}

func id() string {
	random := make([]byte, 6)
	rand.Read(random)
	return hex.EncodeToString(random)
}

type Run struct {
	ID    string
	Name  string
	phase string
	t0    time.Time
}

func NewRun(name string, tags map[string]string) *Run {
	run := &Run{ID: id(), Name: name, t0: time.Now()}
	Send("run_start", map[string]any{"run": run.ID, "name": name, "tags": tags})
	return run
}

func (r *Run) Finish(verdict, summary string) {
	Send("run_end", map[string]any{"run": r.ID, "verdict": verdict, "summary": summary,
		"seconds": time.Since(r.t0).Seconds()})
}

func Adopt(id, name string) *Run {
	return &Run{ID: id, Name: name, t0: time.Now()}
}

type StepSpan struct {
	run     *Run
	name    string
	kind    string
	started time.Time
}

func (r *Run) Step(name, kind string) *StepSpan {
	span := &StepSpan{run: r, name: name, kind: kind, started: time.Now()}
	Send("item_start", map[string]any{"run": r.ID, "item": name, "session": name,
		"itemkind": kind, "phase": name})
	return span
}

func (s *StepSpan) Log(text string) {
	Send("log", map[string]any{"run": s.run.ID, "item": s.name, "session": s.name,
		"phase": s.name, "level": "tool", "text": text})
}

func (s *StepSpan) End(err error) {
	fields := map[string]any{"run": s.run.ID, "item": s.name, "session": s.name,
		"itemkind": s.kind, "phase": s.name, "ok": err == nil,
		"seconds": time.Since(s.started).Seconds()}
	if err != nil {
		fields["error"] = err.Error()
	}
	SendAndWait("item_end", fields)
}

func (r *Run) Note(text string) {
	Send("note", map[string]any{"run": r.ID, "text": text})
}

type PhaseSpan struct {
	run  *Run
	name string
	t0   time.Time
}

func (r *Run) Phase(name string) *PhaseSpan {
	r.phase = name
	Send("phase_start", map[string]any{"run": r.ID, "phase": name})
	return &PhaseSpan{run: r, name: name, t0: time.Now()}
}

func (p *PhaseSpan) End(err error) {
	Send("phase_end", map[string]any{"run": p.run.ID, "phase": p.name,
		"seconds": time.Since(p.t0).Seconds(), "failed": err != nil})
	p.run.phase = ""
}

type SessionSpan struct {
	run               *Run
	ID, Agent, Branch string
	Model             string
	turns             int
	usd               float64
	t0                time.Time
}

func (r *Run) Session(agent, branch, model string) *SessionSpan {
	span := &SessionSpan{run: r, ID: id(), Agent: agent, Branch: branch, Model: model,
		t0: time.Now()}
	Send("session_start", map[string]any{"run": r.ID, "session": span.ID, "agent": agent,
		"branch": branch, "model": model, "phase": r.phase})
	return span
}

func (s *SessionSpan) Turn(note string) {
	s.turns++
	Send("turn", map[string]any{"run": s.run.ID, "session": s.ID, "agent": s.Agent,
		"branch": s.Branch, "phase": s.run.phase, "n": s.turns, "note": note})
}

func (s *SessionSpan) Spend(usd float64, tokensIn, tokensOut int) {
	s.usd += usd
	Send("spend", map[string]any{"run": s.run.ID, "session": s.ID, "agent": s.Agent,
		"phase": s.run.phase, "usd": usd, "tokens_in": tokensIn, "tokens_out": tokensOut})
}

func (s *SessionSpan) Log(text string) {
	Send("log", map[string]any{"run": s.run.ID, "session": s.ID, "agent": s.Agent,
		"branch": s.Branch, "phase": s.run.phase, "text": text})
}

func (s *SessionSpan) End(err error) {
	fields := map[string]any{"run": s.run.ID, "session": s.ID, "agent": s.Agent,
		"seconds": time.Since(s.t0).Seconds(), "turns": s.turns, "usd": s.usd,
		"failed": err != nil}
	if err != nil {
		fields["error"] = err.Error()
	}
	Send("session_end", fields)
}
