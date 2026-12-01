package main

import (
	_ "embed"
	"encoding/json"
	"log"
	"net/http"
)

//go:embed prices.json
var pricesJSON []byte

type priceRow struct {
	Model        string  `json:"model"`
	Name         string  `json:"name"`
	Tier         string  `json:"tier"`
	Input        float64 `json:"input"`
	Output       float64 `json:"output"`
	CacheRead    float64 `json:"cache_read"`
	CacheWrite   float64 `json:"cache_write"`
	CacheWrite1h float64 `json:"cache_write_1h"`
}

type priceSheet struct {
	About       string     `json:"about"`
	Source      string     `json:"source"`
	USSurcharge float64    `json:"us_surcharge"`
	Models      []priceRow `json:"models"`
}

func prices() priceSheet {
	var s priceSheet
	_ = json.Unmarshal(pricesJSON, &s)
	return s
}

func dropOldPrices() {
	var n int
	_ = db.QueryRow(`SELECT count(*) FROM information_schema.columns
	                     WHERE table_schema = current_schema() AND table_name = 'prices'
	                       AND column_name = 'family'`).Scan(&n)
	if n > 0 {
		if _, err := db.Exec(`DROP TABLE prices`); err != nil {
			log.Printf("ammit: prices: %v", err)
		}
	}
}

func seedPrices() {
	mu.Lock()
	defer mu.Unlock()
	if _, err := db.Exec(`DELETE FROM prices`); err != nil {
		log.Printf("ammit: prices: %v", err)
		return
	}
	table := prices()
	for _, model := range table.Models {
		if _, err := db.Exec(`INSERT INTO prices (model, name, tier, input, output, cache_read, cache_write, cache_write_1h, us_surcharge) VALUES (?,?,?,?,?,?,?,?,?)`,
			model.Model, model.Name, model.Tier, model.Input, model.Output, model.CacheRead, model.CacheWrite, model.CacheWrite1h, table.USSurcharge); err != nil {
			log.Printf("ammit: prices: %v", err)
		}
	}
}

const spentSQL = `
WITH billed AS (
	SELECT coalesce(agent,'') a, coalesce(phase,'') ph, coalesce(branch,'') br,
	       sum(coalesce(jnum(payload->'usd'), 0)) usd
	FROM events
	WHERE run = ? AND kind = 'session_end'
	  AND coalesce(jnum(payload->'usd'), 0) > 0
	GROUP BY 1, 2, 3
), counted AS (
	SELECT coalesce(t.agent,'') a, coalesce(t.phase,'') ph, coalesce(t.branch,'') br,
	       sum((coalesce(t.tokens_in,0)*pr.input
	            + greatest(coalesce(t.tokens_out,0), coalesce(t.out_est,0))*pr.output
	            + coalesce(t.cache_read,0)*pr.cache_read
	            + (coalesce(t.cache_write,0) - coalesce(t.cache_write_1h,0))*pr.cache_write
	            + coalesce(t.cache_write_1h,0)*pr.cache_write_1h)/1e6
	           * CASE WHEN t.geo='us' THEN pr.us_surcharge ELSE 1 END) usd
	FROM turns t JOIN prices pr ON pr.model = t.model
	WHERE t.run = ? AND t.tokens_in IS NOT NULL
	GROUP BY 1, 2, 3
)
SELECT coalesce((SELECT sum(usd) FROM billed), 0)
     + coalesce((SELECT sum(c.usd) FROM counted c
                 WHERE NOT EXISTS (SELECT 1 FROM billed b
                                   WHERE b.a = c.a AND b.ph = c.ph AND b.br = c.br)), 0)`

const spentExpr = `(
	coalesce((SELECT sum(coalesce(jnum(e.payload->'usd'),0))
	          FROM events e
	          WHERE e.run = r.run AND e.kind = 'session_end'
	            AND coalesce(jnum(e.payload->'usd'),0) > 0), 0)
	+ coalesce((SELECT sum(u.usd) FROM (
	     SELECT coalesce(t.agent,'') a, coalesce(t.phase,'') ph,
	            coalesce(t.branch,'') br,
	            sum((coalesce(t.tokens_in,0)*pr.input
	                 + greatest(coalesce(t.tokens_out,0), coalesce(t.out_est,0))*pr.output
	                 + coalesce(t.cache_read,0)*pr.cache_read
	                 + (coalesce(t.cache_write,0)-coalesce(t.cache_write_1h,0))*pr.cache_write
	                 + coalesce(t.cache_write_1h,0)*pr.cache_write_1h)/1e6
	                * CASE WHEN t.geo='us' THEN pr.us_surcharge ELSE 1 END) usd
	     FROM turns t JOIN prices pr ON pr.model = t.model
	     WHERE t.run = r.run AND t.tokens_in IS NOT NULL
	     GROUP BY 1,2,3) u
	   WHERE NOT EXISTS (
	     SELECT 1 FROM events e2
	     WHERE e2.run = r.run AND e2.kind = 'session_end'
	       AND coalesce(jnum(e2.payload->'usd'),0) > 0
	       AND coalesce(e2.payload->>'agent','') = u.a
	       AND coalesce(e2.payload->>'phase','') = u.ph
	       AND coalesce(e2.payload->>'branch','') = u.br)), 0))`

func spentUSD(r openRun) float64 {
	mu.Lock()
	defer mu.Unlock()
	var usd float64
	if err := db.QueryRow(spentSQL, r.run, r.run).Scan(&usd); err != nil {
		log.Printf("ammit: spent usd: %v", err)
		return r.usd
	}
	return usd
}

func servePrices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	logWrite(w.Write(pricesJSON))
}
