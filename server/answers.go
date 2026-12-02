package main

import (
	"context"
	"database/sql"
	"log"
	"strings"
	"time"
)

var answerIdle = map[string]string{
	"TaskNotificationMessage": "background",
	"TaskStartedMessage":      "background",
	"TaskUpdatedMessage":      "background",
	"RateLimitEvent":          "retry",
	"ResultMessage":           "",
}

type streamKey struct{ run, branch, agent, phase string }
type agentKey struct{ run, branch, agent string }
type answerAcc struct{ seconds, retry, at float64 }
type bucket struct {
	day          int64
	phase, model string
}

var (
	answerStreams = map[streamKey]*answerAcc{}
	streamModels  = map[agentKey]string{}

	answersLive bool
)

type execer interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
}

var bg = context.Background()

func closeRows(rs *sql.Rows) {
	if err := rs.Err(); err != nil {
		log.Printf("ammit: answers: %v", err)
	}
	if err := rs.Close(); err != nil {
		log.Printf("ammit: answers: %v", err)
	}
}

type answerBatch struct {
	x       execer
	touched map[streamKey]bool
	dirty   map[bucket]bool
	last    float64
}

func newAnswerBatch(x execer) *answerBatch {
	return &answerBatch{x: x, touched: map[streamKey]bool{}, dirty: map[bucket]bool{}}
}

func dayOf(at float64) int64 { return int64(at) / 86400 }

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (b *answerBatch) exec(q string, args ...any) {
	if _, err := b.x.Exec(q, args...); err != nil {
		log.Printf("ammit: answers: %v", err)
	}
}

func (b *answerBatch) add(id int64, at float64, kind, run, branch, phase, agent, wait, msg string,
	seconds float64, retry bool, model string) error {
	if at > b.last {
		b.last = at
	}
	agentID := agentKey{run, branch, agent}
	if kind == "turn" {
		if model == "" || model <= streamModels[agentID] {
			return skipped("a turn with no model, or one not newer than the last, adds nothing")
		}
		streamModels[agentID] = model
		b.exec(`INSERT INTO model_of (run, branch, agent, model) VALUES (?,?,?,?)
		        ON CONFLICT(run, branch, agent) DO UPDATE SET model=excluded.model`,
			run, branch, agent, model)

		for _, table := range []string{"model_answers", "model_idle"} {
			if dayRows, err := b.x.Query(`SELECT DISTINCT day, phase, coalesce(model,'') FROM `+table+`
			        WHERE run=? AND branch=? AND agent=? AND model IS DISTINCT FROM ?`, run, branch, agent, model); err == nil {
				for dayRows.Next() {
					var k bucket
					if dayRows.Scan(&k.day, &k.phase, &k.model) == nil {
						if k.model != "" {
							b.dirty[k] = true
						}
						k.model = model
						b.dirty[k] = true
					}
				}
				_ = dayRows.Err()
				closeRows(dayRows)
			}
			b.exec(`UPDATE `+table+` SET model=? WHERE run=? AND branch=? AND agent=? AND model IS DISTINCT FROM ?`,
				model, run, branch, agent, model)
		}
		return nil
	}
	if kind != "request_end" {
		return skipped("only request_end closes a request")
	}
	streamID := streamKey{run, branch, agent, phase}
	stream := answerStreams[streamID]
	if stream == nil {
		stream = &answerAcc{}
		answerStreams[streamID] = stream
	}
	b.touched[streamID] = true
	stream.at = at
	streamModel := streamModels[agentID]
	if wait != "model" {
		stream.seconds, stream.retry = 0, 0
		return nil
	}
	if idle, ok := answerIdle[msg]; ok {
		if idle == "" || seconds == 0 {
			return skipped("no idle time to add")
		}
		b.exec(`INSERT INTO model_idle (event_id, at, day, run, branch, agent, phase, model, kind, seconds)
		        VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
			id, at, dayOf(at), run, branch, agent, phase, nullable(streamModel), idle, seconds)
		if streamModel != "" {
			b.dirty[bucket{dayOf(at), phase, streamModel}] = true
		}
		return nil
	}
	stream.seconds += seconds
	if retry {
		stream.retry += seconds
	}
	if msg != "AssistantMessage" {
		return skipped("only AssistantMessage closes a stream")
	}
	b.exec(`INSERT INTO model_answers (event_id, at, day, run, branch, agent, phase, model, seconds, retry_s)
	        VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		id, at, dayOf(at), run, branch, agent, phase, nullable(streamModel), stream.seconds, stream.retry)
	if streamModel != "" {
		b.dirty[bucket{dayOf(at), phase, streamModel}] = true
	}
	stream.seconds, stream.retry = 0, 0
	return nil
}

func (b *answerBatch) flush() {
	for streamID := range b.touched {
		stream := answerStreams[streamID]
		b.exec(`INSERT INTO model_streams (run, branch, agent, phase, seconds, retry_s, at)
		        VALUES (?,?,?,?,?,?,?)
		        ON CONFLICT (run, branch, agent, phase) DO UPDATE SET seconds=excluded.seconds,
		          retry_s=excluded.retry_s, at=excluded.at`, streamID.run, streamID.branch, streamID.agent, streamID.phase, stream.seconds, stream.retry, stream.at)
	}
	for dirtyKey := range b.dirty {
		b.exec(`INSERT INTO phase_model_times
		          (day, phase, model, answers, min_s, sum_s, max_s, over_120, retry_s, background_s)
		        SELECT ?1::bigint, ?2::text, ?3::text, count(*), min(seconds), coalesce(sum(seconds),0), max(seconds),
		               coalesce(sum((seconds>120)::int),0),
		               coalesce(sum(retry_s),0) + (SELECT coalesce(sum(seconds),0) FROM model_idle
		                    WHERE day=?1 AND phase=?2 AND model=?3 AND kind='retry'),
		               (SELECT coalesce(sum(seconds),0) FROM model_idle
		                    WHERE day=?1 AND phase=?2 AND model=?3 AND kind='background')
		        FROM model_answers WHERE day=?1 AND phase=?2 AND model=?3
		        ON CONFLICT (day, phase, model) DO UPDATE SET answers=excluded.answers,
		          min_s=excluded.min_s, sum_s=excluded.sum_s, max_s=excluded.max_s,
		          over_120=excluded.over_120, retry_s=excluded.retry_s,
		          background_s=excluded.background_s`, dirtyKey.day, dirtyKey.phase, dirtyKey.model)
	}
	if b.last > 0 {
		b.exec(`INSERT INTO lift_marks (name, at) VALUES ('answers', ?)
		        ON CONFLICT(name) DO UPDATE SET at=greatest(lift_marks.at, excluded.at)`, b.last)
	}
	b.touched, b.dirty = map[streamKey]bool{}, map[bucket]bool{}
}

func liftAnswer(id int64, at float64, e event) error {
	if !answersLive {
		return skipped("the answers index is off")
	}
	kind := e.s("kind")
	if kind != "turn" && kind != "request_end" {
		return skipped("only turn and request_end events become answers")
	}
	batch := newAnswerBatch(db)
	noteSkip("answerBatch.add", batch.add(id, at, kind, e.s("run"), e.s("branch"), e.s("phase"), e.s("agent"), e.s("wait"),
		e.s("msg"), e.f("seconds"), strings.Contains(e.s("detail"), "api_retry"), e.s("model")))
	batch.flush()
	return nil
}

func backfillAnswers() {
	started := time.Now()
	mu.Lock()
	var mark float64
	err := db.QueryRowContext(bg, `SELECT coalesce((SELECT at FROM lift_marks WHERE name='answers'),
	                              (SELECT min(at)-1 FROM events WHERE kind IN ('request_end','turn')), 0)`).Scan(&mark)
	if err != nil {
		log.Printf("ammit: answers backfill: %v", err)
	}
	loadAnswerState()
	mu.Unlock()
	const slice = 6 * 3600.0
	lifted := 0
	for {
		mu.Lock()
		now := float64(time.Now().Unix())
		until := mark + slice
		last := until >= now
		if last {
			until = 1e12
		}
		txn, err := db.BeginTx(bg, nil)
		if err != nil {
			mu.Unlock()
			log.Printf("ammit: answers backfill: %v", err)
			return
		}
		batch := newAnswerBatch(txn)
		eventRows, err := txn.QueryContext(bg, `SELECT id, at, kind, coalesce(run,''), coalesce(branch,''), coalesce(phase,''),
		        coalesce(agent,''), coalesce(payload->>'wait',''),
		        coalesce(payload->>'msg',''), coalesce(jnum(payload->'seconds'),0),
		        strpos(coalesce(payload->>'detail',''),'api_retry')>0,
		        coalesce(payload->>'model','')
		        FROM events WHERE kind IN ('request_end','turn') AND at > ? AND at <= ? ORDER BY at, id`, mark, until)
		if err != nil {
			_ = txn.Rollback()
			mu.Unlock()
			log.Printf("ammit: answers backfill: %v", err)
			return
		}
		type ev struct {
			id                                            int64
			at, s                                         float64
			kind, run, branch, phase, agent, wait, msg, m string
			retry                                         bool
		}
		var evs []ev
		for eventRows.Next() {
			var e ev
			if eventRows.Scan(&e.id, &e.at, &e.kind, &e.run, &e.branch, &e.phase, &e.agent, &e.wait, &e.msg,
				&e.s, &e.retry, &e.m) == nil {
				evs = append(evs, e)
			}
		}
		_ = eventRows.Err()
		closeRows(eventRows)
		for _, pendingEvent := range evs {
			noteSkip("answerBatch.add", batch.add(pendingEvent.id, pendingEvent.at, pendingEvent.kind, pendingEvent.run, pendingEvent.branch, pendingEvent.phase, pendingEvent.agent, pendingEvent.wait, pendingEvent.msg, pendingEvent.s, pendingEvent.retry, pendingEvent.m))
		}
		lifted += len(evs)
		if batch.last == 0 && !last {
			batch.last = until
		}
		batch.flush()
		if err := txn.Commit(); err != nil {
			log.Printf("ammit: answers backfill: %v", err)
		}
		if last {
			answersLive = true

			if _, err := db.ExecContext(bg, `DELETE FROM model_streams WHERE at < ?`, now-86400); err != nil {
				log.Printf("ammit: answers: %v", err)
			}
			mu.Unlock()
			break
		}
		mu.Unlock()
		mark = until
		time.Sleep(20 * time.Millisecond)
	}
	log.Printf("ammit: answers: replayed %d events in %s; live", lifted, time.Since(started).Round(time.Millisecond))
}

func loadAnswerState() {
	if streamRows, err := db.QueryContext(bg, `SELECT run, branch, agent, phase, seconds, retry_s, at FROM model_streams`); err == nil {
		for streamRows.Next() {
			var k streamKey
			stream := &answerAcc{}
			if streamRows.Scan(&k.run, &k.branch, &k.agent, &k.phase, &stream.seconds, &stream.retry, &stream.at) == nil {
				answerStreams[k] = stream
			}
		}
		_ = streamRows.Err()
		closeRows(streamRows)
	}
	if modelRows, err := db.QueryContext(bg, `SELECT run, branch, agent, model FROM model_of`); err == nil {
		for modelRows.Next() {
			var k agentKey
			var m string
			if modelRows.Scan(&k.run, &k.branch, &k.agent, &m) == nil {
				streamModels[k] = m
			}
		}
		_ = modelRows.Err()
		closeRows(modelRows)
	}
}

const answerSummary = `(WITH a AS (
    SELECT phase, model, seconds, retry_s FROM model_answers
    WHERE at*1000 >= $__from AND at*1000 <= $__to AND phase <> '' AND model IS NOT NULL),
  r AS (SELECT phase, model, seconds, retry_s,
          row_number() OVER (PARTITION BY phase, model ORDER BY seconds) - 1 AS i,
          count(*) OVER (PARTITION BY phase, model) AS n FROM a),
  g AS (SELECT phase, model, max(n) AS answers, min(seconds) AS mn, avg(seconds) AS av, max(seconds) AS mx,
          max(CASE WHEN i = n/2 THEN seconds END) AS p50,
          max(CASE WHEN i = trunc(n*0.9) THEN seconds END) AS p90,
          max(CASE WHEN i = trunc(n*0.99) THEN seconds END) AS p99,
          100.0*sum((seconds > 120)::int)/max(n) AS over, sum(seconds) AS total, sum(retry_s) AS rs
        FROM r GROUP BY phase, model),
  idle AS (SELECT phase, model,
          sum(CASE WHEN kind='background' THEN seconds ELSE 0 END) AS bg,
          sum(CASE WHEN kind='retry' THEN seconds ELSE 0 END) AS rl
        FROM model_idle WHERE at*1000 >= $__from AND at*1000 <= $__to AND model IS NOT NULL
        GROUP BY phase, model)
  SELECT g.phase AS phase, g.model AS model, answers,
         round(mn,1) AS min_s, round(av,1) AS avg_s, round(p50,1) AS p50_s, round(p90,1) AS p90_s,
         round(p99,1) AS p99_s, round(mx,0) AS max_s, round(over,2) AS over_2min_pct,
         round(coalesce(rs,0) + coalesce(idle.rl,0), 0) AS retry_s,
         round(100.0*(coalesce(rs,0) + coalesce(idle.rl,0))/greatest(total,1), 1) AS retry_pct,
         round(coalesce(idle.bg,0), 0) AS background_s
  FROM g LEFT JOIN idle ON idle.phase = g.phase AND idle.model = g.model) AS model_answers_summary`

func fillAnswers(q string) string {
	return strings.ReplaceAll(q, "$__model_answers", answerSummary)
}
