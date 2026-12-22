package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type memProductRow struct {
	manifestName string
	manifestYAML string
	updatedAt    float64
	active       int64
}

type memProductStore struct {
	mu   sync.Mutex
	rows map[string]*memProductRow
}

func (s *memProductStore) Open(string) (driver.Conn, error) {
	return &memProductConn{store: s}, nil
}

type memProductConn struct{ store *memProductStore }

func (c *memProductConn) Prepare(string) (driver.Stmt, error) { return nil, nil }
func (c *memProductConn) Close() error                        { return nil }
func (c *memProductConn) Begin() (driver.Tx, error)           { return &memProductTx{}, nil }

type memProductTx struct{}

func (t *memProductTx) Commit() error   { return nil }
func (t *memProductTx) Rollback() error { return nil }

func (c *memProductConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if strings.Contains(query, "UPDATE product_manifests SET active = 0") {
		for _, storedRow := range c.store.rows {
			storedRow.active = 0
		}
		return driver.RowsAffected(len(c.store.rows)), nil
	}
	if strings.Contains(query, "INSERT INTO product_manifests") {
		manifestName := args[0].Value.(string)
		manifestYAML := args[1].Value.(string)
		updatedAt := args[2].Value.(float64)
		c.store.rows[manifestName] = &memProductRow{
			manifestName: manifestName,
			manifestYAML: manifestYAML,
			updatedAt:    updatedAt,
			active:       1,
		}
		return driver.RowsAffected(1), nil
	}
	return driver.RowsAffected(0), nil
}

func (c *memProductConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if strings.Contains(query, "SELECT count(*) FROM product_manifests") {
		return &memRows{cols: []string{"count"}, vals: [][]driver.Value{{int64(len(c.store.rows))}}}, nil
	}
	if strings.Contains(query, "WHERE name =") {
		matchedRow, ok := c.store.rows[args[0].Value.(string)]
		if !ok {
			return &memRows{cols: []string{"body"}}, nil
		}
		return &memRows{cols: []string{"body"}, vals: [][]driver.Value{{matchedRow.manifestYAML}}}, nil
	}
	var bestRow *memProductRow
	for _, candidateRow := range c.store.rows {
		if bestRow == nil || candidateRow.active > bestRow.active || (candidateRow.active == bestRow.active && candidateRow.updatedAt > bestRow.updatedAt) {
			bestRow = candidateRow
		}
	}
	if bestRow == nil {
		return &memRows{cols: []string{"body"}}, nil
	}
	return &memRows{cols: []string{"body"}, vals: [][]driver.Value{{bestRow.manifestYAML}}}, nil
}

type memRows struct {
	cols []string
	vals [][]driver.Value
	idx  int
}

func (r *memRows) Columns() []string { return r.cols }
func (r *memRows) Close() error      { return nil }
func (r *memRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.vals) {
		return io.EOF
	}
	copy(dest, r.vals[r.idx])
	r.idx++
	return nil
}

var (
	memDriverOnce sync.Once
	memStore      = &memProductStore{rows: map[string]*memProductRow{}}
)

func openTestProductDB(t *testing.T) *DB {
	t.Helper()
	memDriverOnce.Do(func() {
		sql.Register("mem_product", memStore)
	})
	memStore.mu.Lock()
	memStore.rows = map[string]*memProductRow{}
	memStore.mu.Unlock()
	sqlDB, err := sql.Open("mem_product", "")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return &DB{sqlDB}
}

func TestServeProductDatabaseAndSeed(t *testing.T) {
	origDB := db
	db = openTestProductDB(t)
	defer func() { db = origDB }()

	seedDir := t.TempDir()
	seedPath := filepath.Join(seedDir, "product.yml")
	firstYAML := "name: first-prod\nrepos:\n- r1\nservices:\n- s1\nsuite:\n  root: .\n"
	if err := os.WriteFile(seedPath, []byte(firstYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	seedStatus := seedProductFromFile(context.Background(), seedPath)
	if !strings.Contains(seedStatus, "seeded product manifest") {
		t.Fatalf("seedStatus = %q, want seeded message", seedStatus)
	}

	mux := http.NewServeMux()
	serveProduct(mux, seedPath)

	req := httptest.NewRequest(http.MethodGet, "/product.yml", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != firstYAML {
		t.Fatalf("GET /product.yml = %d %q, want 200 %q", rec.Code, rec.Body.String(), firstYAML)
	}

	etag := rec.Header().Get("ETag")
	req304 := httptest.NewRequest(http.MethodGet, "/product.yml", nil)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	mux.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("conditional GET = %d, want 304", rec304.Code)
	}

	secondYAML := "name: second-prod\nrepos:\n- r2\nservices:\n- s2\nsuite:\n  root: .\n"
	putReq := httptest.NewRequest(http.MethodPut, "/product.yml", bytes.NewBufferString(secondYAML))
	putRec := httptest.NewRecorder()
	mux.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusNoContent {
		t.Fatalf("PUT /product.yml = %d %q, want 204", putRec.Code, putRec.Body.String())
	}

	recActive := httptest.NewRecorder()
	mux.ServeHTTP(recActive, httptest.NewRequest(http.MethodGet, "/product.yml", nil))
	if recActive.Code != http.StatusOK || recActive.Body.String() != secondYAML {
		t.Fatalf("active GET = %d %q, want %q", recActive.Code, recActive.Body.String(), secondYAML)
	}
	recNamed := httptest.NewRecorder()
	mux.ServeHTTP(recNamed, httptest.NewRequest(http.MethodGet, "/product.yml?name=first-prod", nil))
	if recNamed.Code != http.StatusOK || recNamed.Body.String() != firstYAML {
		t.Fatalf("named GET = %d %q, want %q", recNamed.Code, recNamed.Body.String(), firstYAML)
	}

	diskBytes, _ := os.ReadFile(seedPath)
	if string(diskBytes) != firstYAML {
		t.Fatalf("seed file unexpectedly modified: %q", string(diskBytes))
	}
}
