package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const productSchema = `
CREATE TABLE IF NOT EXISTS product_manifests (
    name       TEXT PRIMARY KEY,
    body       TEXT NOT NULL,
    updated_at double precision NOT NULL,
    active     bigint NOT NULL DEFAULT 0
);`

var productRequired = []string{"name", "repos", "services", "suite"}

const productMaxBytes = 1 << 20

func productBroken(body []byte) (map[string]any, []string) {
	var doc map[string]any
	if err := yaml.Unmarshal(body, &doc); err != nil {
		return nil, []string{"does not parse as YAML: " + err.Error()}
	}
	if doc == nil {
		return nil, []string{"is not a mapping"}
	}
	var bad []string
	for _, required := range productRequired {
		if _, ok := doc[required]; !ok {
			bad = append(bad, "missing "+required)
		}
	}
	return doc, bad
}

func productName(manifest map[string]any) string {
	rawName, _ := manifest["name"].(string)
	return strings.TrimSpace(rawName)
}

func jsonable(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		for field, fieldValue := range typed {
			typed[field] = jsonable(fieldValue)
		}
		return typed
	case map[any]any:
		converted := make(map[string]any, len(typed))
		for field, fieldValue := range typed {
			converted[fmt.Sprint(field)] = jsonable(fieldValue)
		}
		return converted
	case []any:
		for index, element := range typed {
			typed[index] = jsonable(element)
		}
		return typed
	}
	return v
}

func etagOf(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

func writeProductDB(ctx context.Context, manifestName string, manifestBytes []byte) error {
	now := float64(time.Now().UnixNano()) / 1e9
	mu.Lock()
	defer mu.Unlock()
	txn, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := txn.ExecContext(ctx, `UPDATE product_manifests SET active = 0 WHERE active <> 0`); err != nil {
		_ = txn.Rollback()
		return err
	}
	if _, err := txn.ExecContext(ctx, `
		INSERT INTO product_manifests (name, body, updated_at, active)
		VALUES (?, ?, ?, 1)
		ON CONFLICT (name) DO UPDATE SET body = excluded.body, updated_at = excluded.updated_at, active = 1`,
		manifestName, string(manifestBytes), now); err != nil {
		_ = txn.Rollback()
		return err
	}
	return txn.Commit()
}

func readProductDB(ctx context.Context, manifestName string) ([]byte, error) {
	mu.Lock()
	defer mu.Unlock()
	var manifestText string
	var err error
	if manifestName != "" {
		err = db.QueryRowContext(ctx, `SELECT body FROM product_manifests WHERE name = ?`, manifestName).Scan(&manifestText)
	} else {
		err = db.QueryRowContext(ctx, `SELECT body FROM product_manifests ORDER BY active DESC, updated_at DESC LIMIT 1`).Scan(&manifestText)
	}
	if err != nil {
		return nil, err
	}
	return []byte(manifestText), nil
}

func seedProductFromFile(ctx context.Context, path string) string {
	if db == nil || strings.TrimSpace(path) == "" {
		return "no database or product seed path"
	}
	mu.Lock()
	var count int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM product_manifests`).Scan(&count)
	mu.Unlock()
	if err != nil {
		return fmt.Sprintf("could not check product_manifests: %v", err)
	}
	if count > 0 {
		return fmt.Sprintf("product_manifests already holds %d manifest(s)", count)
	}
	seedBytes, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return fmt.Sprintf("no seed file at %s (%v)", path, err)
	}
	seedManifest, broken := productBroken(seedBytes)
	if len(broken) > 0 {
		return fmt.Sprintf("not seeding from %s: %s", path, strings.Join(broken, "; "))
	}
	seedName := productName(seedManifest)
	if seedName == "" {
		return fmt.Sprintf("not seeding from %s: missing name", path)
	}
	if err := writeProductDB(ctx, seedName, seedBytes); err != nil {
		return fmt.Sprintf("could not seed %q from %s: %v", seedName, path, err)
	}
	return fmt.Sprintf("seeded product manifest %q (%d bytes) into database", seedName, len(seedBytes))
}

func serveProduct(mux *http.ServeMux, path string) {
	read := func(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
		var stored []byte
		var err error
		if db != nil {
			stored, err = readProductDB(r.Context(), strings.TrimSpace(r.URL.Query().Get("name")))
		} else {
			stored, err = os.ReadFile(filepath.Clean(path))
		}
		if err != nil {
			msg := err.Error()
			if errors.Is(err, sql.ErrNoRows) {
				msg = "no product manifest stored"
			}
			http.Error(w, "ammit holds no product: "+msg, http.StatusServiceUnavailable)
			return nil, false
		}
		tag := etagOf(stored)
		w.Header().Set("ETag", tag)
		if strings.Contains(r.Header.Get("If-None-Match"), tag) {
			w.WriteHeader(http.StatusNotModified)
			return nil, false
		}
		return stored, true
	}
	mux.HandleFunc("GET /product.yml", func(w http.ResponseWriter, r *http.Request) {
		posted, ok := read(w, r)
		if !ok {
			// why: read already answered the client
			return
		}
		w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
		if _, err := w.Write(posted); err != nil {
			log.Printf("ammit: product not sent: %v", err)
		}
	})
	mux.HandleFunc("GET /product", func(w http.ResponseWriter, r *http.Request) {
		posted, ok := read(w, r)
		if !ok {
			// why: read already answered the client
			return
		}
		product, broken := productBroken(posted)
		if len(broken) > 0 {
			http.Error(w, "the product ammit holds is broken: "+strings.Join(broken, "; "), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, jsonable(product))
	})
	mux.HandleFunc("PUT /product.yml", func(w http.ResponseWriter, r *http.Request) {
		posted, err := io.ReadAll(io.LimitReader(r.Body, productMaxBytes))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		parsedManifest, broken := productBroken(posted)
		if len(broken) > 0 {
			http.Error(w, "refused, this is not a product:\n"+strings.Join(broken, "\n"), http.StatusBadRequest)
			return
		}
		manifestName := productName(parsedManifest)
		if manifestName == "" {
			http.Error(w, "refused, this is not a product:\nempty name", http.StatusBadRequest)
			return
		}
		if db != nil {
			if err := writeProductDB(r.Context(), manifestName, posted); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if err := os.WriteFile(filepath.Clean(path), posted, 0o600); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		log.Printf("ammit: product %q replaced (%d bytes)", manifestName, len(posted))
		w.WriteHeader(http.StatusNoContent)
	})
}
