package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.yaml.in/yaml/v3"
)

type memProductRow struct {
	name            string
	root            string
	customer        string
	mapCheckout     string
	tracker         string
	repos           string
	branchVars      string
	sourceFallbacks string
	services        string
	suite           string
	synonyms        string
	rules           string
	prompt          string
	requiresFiles   string
	externalHosts   string
	credentials     string
	checks          string
	configFiles     string
	requirements    string
	backendFlags    string
	settings        string
	extra           string
	updatedAt       float64
	active          int64
}

type memStandRow struct {
	productName string
	standName   string
	addresses   string
	deploy      string
	disabled    string
	services    string
	access      string
	sources     string
	extra       string
}

type memPipelineRow struct {
	productName  string
	pipelineName string
	position     int64
	keyColumns   string
	windowColumn string
	hops         string
	extra        string
}

type memRelationalStore struct {
	mu        sync.Mutex
	products  map[string]*memProductRow
	stands    map[string][]memStandRow
	pipelines map[string][]memPipelineRow
}

func (s *memRelationalStore) Open(string) (driver.Conn, error) {
	return &memRelationalConn{store: s}, nil
}

type memRelationalConn struct{ store *memRelationalStore }

func (c *memRelationalConn) Prepare(string) (driver.Stmt, error) { return nil, nil }
func (c *memRelationalConn) Close() error                        { return nil }
func (c *memRelationalConn) Begin() (driver.Tx, error)           { return &memRelationalTx{}, nil }

type memRelationalTx struct{}

func (t *memRelationalTx) Commit() error   { return nil }
func (t *memRelationalTx) Rollback() error { return nil }

func (c *memRelationalConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	switch {
	case strings.Contains(query, "UPDATE products SET active = 0"):
		for _, storedProduct := range c.store.products {
			storedProduct.active = 0
		}
		return driver.RowsAffected(len(c.store.products)), nil
	case strings.Contains(query, "INSERT INTO products"):
		productName := args[0].Value.(string)
		c.store.products[productName] = &memProductRow{
			name:            productName,
			root:            args[1].Value.(string),
			customer:        args[2].Value.(string),
			mapCheckout:     args[3].Value.(string),
			tracker:         args[4].Value.(string),
			repos:           args[5].Value.(string),
			branchVars:      args[6].Value.(string),
			sourceFallbacks: args[7].Value.(string),
			services:        args[8].Value.(string),
			suite:           args[9].Value.(string),
			synonyms:        args[10].Value.(string),
			rules:           args[11].Value.(string),
			prompt:          args[12].Value.(string),
			requiresFiles:   args[13].Value.(string),
			externalHosts:   args[14].Value.(string),
			credentials:     args[15].Value.(string),
			checks:          args[16].Value.(string),
			configFiles:     args[17].Value.(string),
			requirements:    args[18].Value.(string),
			backendFlags:    args[19].Value.(string),
			settings:        args[20].Value.(string),
			extra:           args[21].Value.(string),
			updatedAt:       args[22].Value.(float64),
			active:          1,
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(query, "DELETE FROM product_stands"):
		delete(c.store.stands, args[0].Value.(string))
		return driver.RowsAffected(1), nil
	case strings.Contains(query, "INSERT INTO product_stands"):
		productName := args[0].Value.(string)
		c.store.stands[productName] = append(c.store.stands[productName], memStandRow{
			productName: productName,
			standName:   args[1].Value.(string),
			addresses:   args[2].Value.(string),
			deploy:      args[3].Value.(string),
			disabled:    args[4].Value.(string),
			services:    args[5].Value.(string),
			access:      args[6].Value.(string),
			sources:     args[7].Value.(string),
			extra:       args[8].Value.(string),
		})
		return driver.RowsAffected(1), nil
	case strings.Contains(query, "DELETE FROM product_pipelines"):
		delete(c.store.pipelines, args[0].Value.(string))
		return driver.RowsAffected(1), nil
	case strings.Contains(query, "INSERT INTO product_pipelines"):
		productName := args[0].Value.(string)
		c.store.pipelines[productName] = append(c.store.pipelines[productName], memPipelineRow{
			productName:  productName,
			pipelineName: args[1].Value.(string),
			position:     args[2].Value.(int64),
			keyColumns:   args[3].Value.(string),
			windowColumn: args[4].Value.(string),
			hops:         args[5].Value.(string),
			extra:        args[6].Value.(string),
		})
		return driver.RowsAffected(1), nil
	}
	return driver.RowsAffected(0), nil
}

func (c *memRelationalConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if strings.Contains(query, "SELECT count(*) FROM products") {
		return &memRows{cols: []string{"count"}, vals: [][]driver.Value{{int64(len(c.store.products))}}}, nil
	}
	if strings.Contains(query, "FROM product_stands") {
		productName := args[0].Value.(string)
		standEntries := c.store.stands[productName]
		rowValues := make([][]driver.Value, 0, len(standEntries))
		for _, standEntry := range standEntries {
			rowValues = append(rowValues, []driver.Value{
				standEntry.productName, standEntry.standName, standEntry.addresses, standEntry.deploy,
				standEntry.disabled, standEntry.services, standEntry.access,
				standEntry.sources, standEntry.extra,
			})
		}
		return &memRows{
			cols: []string{"product_name", "stand_name", "addresses", "deploy", "disabled", "services", "access", "sources", "extra"},
			vals: rowValues,
		}, nil
	}
	if strings.Contains(query, "FROM product_pipelines") {
		productName := args[0].Value.(string)
		pipelineEntries := c.store.pipelines[productName]
		rowValues := make([][]driver.Value, 0, len(pipelineEntries))
		for _, pipelineEntry := range pipelineEntries {
			rowValues = append(rowValues, []driver.Value{
				pipelineEntry.productName, pipelineEntry.pipelineName, pipelineEntry.position,
				pipelineEntry.keyColumns, pipelineEntry.windowColumn, pipelineEntry.hops, pipelineEntry.extra,
			})
		}
		return &memRows{
			cols: []string{"product_name", "pipeline_name", "position", "key_columns", "window_column", "hops", "extra"},
			vals: rowValues,
		}, nil
	}
	var selectedProduct *memProductRow
	if strings.Contains(query, "WHERE name =") {
		selectedProduct = c.store.products[args[0].Value.(string)]
	} else {
		for _, candidateProduct := range c.store.products {
			if selectedProduct == nil || candidateProduct.active > selectedProduct.active || (candidateProduct.active == selectedProduct.active && candidateProduct.updatedAt > selectedProduct.updatedAt) {
				selectedProduct = candidateProduct
			}
		}
	}
	cols := []string{
		"name", "root", "customer", "map_checkout", "tracker", "repos", "branch_vars",
		"source_fallbacks", "services", "suite", "synonyms", "rules", "prompt",
		"requires_files", "external_hosts", "credentials", "checks", "config_files",
		"requirements", "backend_flags", "settings", "extra", "updated_at", "active",
	}
	if selectedProduct == nil {
		return &memRows{cols: cols}, nil
	}
	return &memRows{
		cols: cols,
		vals: [][]driver.Value{{
			selectedProduct.name, selectedProduct.root, selectedProduct.customer,
			selectedProduct.mapCheckout, selectedProduct.tracker, selectedProduct.repos,
			selectedProduct.branchVars, selectedProduct.sourceFallbacks,
			selectedProduct.services, selectedProduct.suite, selectedProduct.synonyms,
			selectedProduct.rules, selectedProduct.prompt, selectedProduct.requiresFiles,
			selectedProduct.externalHosts, selectedProduct.credentials,
			selectedProduct.checks, selectedProduct.configFiles,
			selectedProduct.requirements, selectedProduct.backendFlags,
			selectedProduct.settings, selectedProduct.extra,
			selectedProduct.updatedAt, selectedProduct.active,
		}},
	}, nil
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
	memStore      = &memRelationalStore{
		products:  map[string]*memProductRow{},
		stands:    map[string][]memStandRow{},
		pipelines: map[string][]memPipelineRow{},
	}
)

func openTestProductDB(t *testing.T) *DB {
	t.Helper()
	memDriverOnce.Do(func() {
		sql.Register("mem_product", memStore)
	})
	memStore.mu.Lock()
	memStore.products = map[string]*memProductRow{}
	memStore.stands = map[string][]memStandRow{}
	memStore.pipelines = map[string][]memPipelineRow{}
	memStore.mu.Unlock()
	sqlDB, err := sql.Open("mem_product", "")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return &DB{sqlDB}
}

func TestServeProductRelationalStorageAndSeed(t *testing.T) {
	origDB := db
	db = openTestProductDB(t)
	defer func() { db = origDB }()

	seedDir := t.TempDir()
	seedPath := filepath.Join(seedDir, "product.yml")
	firstYAML := `name: first-prod
root: ~/work/first
customer: acme
repos:
  - repo-a
services:
  - svc-a
suite:
  root: suite
  service_urls:
    svc-a: SVC_A_URL
stands:
  docker:
    addresses:
      envd_url: http://envd:9100
    compose_file: ~/work/first/.revisore/overlay.compose.yml
    services:
      svc-a:
        port: 8080
pipelines:
  - name: pipe-one
    key:
      - id
    window_column: created_at
    hops:
      - name: source
        query: echo ok
settings:
  PRODUCT_BRANCH: uat
`
	if err := os.WriteFile(seedPath, []byte(firstYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	seedStatus := seedProductFromFile(context.Background(), seedPath)
	if !strings.Contains(seedStatus, "seeded product manifest") {
		t.Fatalf("seedStatus = %q, want seeded message", seedStatus)
	}

	memStore.mu.Lock()
	storedFirst := memStore.products["first-prod"]
	storedStands := memStore.stands["first-prod"]
	storedPipelines := memStore.pipelines["first-prod"]
	memStore.mu.Unlock()
	if storedFirst == nil || storedFirst.root != "~/work/first" || storedFirst.customer != "acme" {
		t.Fatalf("stored product row = %+v, want relational columns populated", storedFirst)
	}
	if len(storedStands) != 1 || storedStands[0].standName != "docker" || !strings.Contains(storedStands[0].extra, "overlay.compose.yml") {
		t.Fatalf("stored stands = %+v, want docker stand row", storedStands)
	}
	if len(storedPipelines) != 1 || storedPipelines[0].pipelineName != "pipe-one" || storedPipelines[0].windowColumn != "created_at" {
		t.Fatalf("stored pipelines = %+v, want pipe-one row", storedPipelines)
	}

	mux := http.NewServeMux()
	serveProduct(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/product.yml", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /product.yml = %d %q, want 200", rec.Code, rec.Body.String())
	}
	var roundTripped map[string]any
	if err := yaml.Unmarshal(rec.Body.Bytes(), &roundTripped); err != nil {
		t.Fatalf("YAML unmarshal GET /product.yml: %v", err)
	}
	if roundTripped["name"] != "first-prod" || roundTripped["customer"] != "acme" {
		t.Fatalf("roundTripped = %+v", roundTripped)
	}

	recJSON := httptest.NewRecorder()
	mux.ServeHTTP(recJSON, httptest.NewRequest(http.MethodGet, "/product", nil))
	if recJSON.Code != http.StatusOK {
		t.Fatalf("GET /product = %d %q, want 200", recJSON.Code, recJSON.Body.String())
	}
	var jsonPayload map[string]any
	if err := json.Unmarshal(recJSON.Body.Bytes(), &jsonPayload); err != nil {
		t.Fatalf("JSON unmarshal GET /product: %v", err)
	}
	standsObj, _ := jsonPayload["stands"].(map[string]any)
	dockerStand, _ := standsObj["docker"].(map[string]any)
	if dockerStand["compose_file"] != "~/work/first/.revisore/overlay.compose.yml" {
		t.Fatalf("GET /product docker stand = %+v, want inline compose_file preserved", dockerStand)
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
	mux.ServeHTTP(recActive, httptest.NewRequest(http.MethodGet, "/product", nil))
	var activePayload map[string]any
	_ = json.Unmarshal(recActive.Body.Bytes(), &activePayload)
	if recActive.Code != http.StatusOK || activePayload["name"] != "second-prod" {
		t.Fatalf("active GET /product = %d %+v, want second-prod", recActive.Code, activePayload)
	}

	recNamed := httptest.NewRecorder()
	mux.ServeHTTP(recNamed, httptest.NewRequest(http.MethodGet, "/product?name=first-prod", nil))
	var namedPayload map[string]any
	_ = json.Unmarshal(recNamed.Body.Bytes(), &namedPayload)
	if recNamed.Code != http.StatusOK || namedPayload["name"] != "first-prod" {
		t.Fatalf("named GET /product = %d %+v, want first-prod", recNamed.Code, namedPayload)
	}
}

func TestBuildUpsertSQLAllConflictColumns(t *testing.T) {
	columns := []dbColumn{{columnName: "product_name"}, {columnName: "stand_name"}}
	generatedSQL := buildUpsertSQL("product_stands", columns, []string{"product_name", "stand_name"})
	if !strings.HasSuffix(generatedSQL, "ON CONFLICT (product_name, stand_name) DO NOTHING") {
		t.Fatalf("generatedSQL = %q, want DO NOTHING", generatedSQL)
	}
}
