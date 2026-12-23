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
CREATE TABLE IF NOT EXISTS products (
    name             TEXT PRIMARY KEY,
    root             TEXT NOT NULL DEFAULT '',
    customer         TEXT NOT NULL DEFAULT '',
    map_checkout     TEXT NOT NULL DEFAULT '',
    tracker          jsonb NOT NULL DEFAULT '{}',
    repos            jsonb NOT NULL DEFAULT '[]',
    branch_vars      jsonb NOT NULL DEFAULT '{}',
    source_fallbacks jsonb NOT NULL DEFAULT '[]',
    services         jsonb NOT NULL DEFAULT '[]',
    suite            jsonb NOT NULL DEFAULT '{}',
    synonyms         jsonb NOT NULL DEFAULT '{}',
    rules            jsonb NOT NULL DEFAULT '{}',
    prompt           jsonb NOT NULL DEFAULT '{}',
    requires_files   jsonb NOT NULL DEFAULT '[]',
    external_hosts   jsonb NOT NULL DEFAULT '[]',
    credentials      jsonb NOT NULL DEFAULT '{}',
    checks           jsonb NOT NULL DEFAULT '{}',
    config_files     jsonb NOT NULL DEFAULT '[]',
    requirements     jsonb NOT NULL DEFAULT '{}',
    backend_flags    jsonb NOT NULL DEFAULT '{}',
    settings         jsonb NOT NULL DEFAULT '{}',
    extra            jsonb NOT NULL DEFAULT '{}',
    updated_at       double precision NOT NULL,
    active           bigint NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS product_stands (
    product_name TEXT NOT NULL,
    stand_name   TEXT NOT NULL,
    addresses    jsonb NOT NULL DEFAULT '{}',
    deploy       TEXT NOT NULL DEFAULT '',
    disabled     jsonb NOT NULL DEFAULT '[]',
    services     jsonb NOT NULL DEFAULT '{}',
    access       jsonb NOT NULL DEFAULT '{}',
    sources      jsonb NOT NULL DEFAULT '{}',
    extra        jsonb NOT NULL DEFAULT '{}',
    PRIMARY KEY (product_name, stand_name)
);
CREATE TABLE IF NOT EXISTS product_pipelines (
    product_name  TEXT NOT NULL,
    pipeline_name TEXT NOT NULL,
    position      bigint NOT NULL,
    key_columns   jsonb NOT NULL DEFAULT '[]',
    window_column TEXT NOT NULL DEFAULT '',
    hops          jsonb NOT NULL DEFAULT '[]',
    extra         jsonb NOT NULL DEFAULT '{}',
    PRIMARY KEY (product_name, pipeline_name)
);`

type ProductStand struct {
	ProductName string         `db:"product_name" yaml:"-" json:"-"`
	StandName   string         `db:"stand_name" yaml:"-" json:"-"`
	Addresses   map[string]any `db:"addresses,json" yaml:"addresses,omitempty" json:"addresses,omitempty"`
	Deploy      string         `db:"deploy" yaml:"deploy,omitempty" json:"deploy,omitempty"`
	Disabled    []string       `db:"disabled,json_array" yaml:"disabled,omitempty" json:"disabled,omitempty"`
	Services    map[string]any `db:"services,json" yaml:"services,omitempty" json:"services,omitempty"`
	Access      map[string]any `db:"access,json" yaml:"access,omitempty" json:"access,omitempty"`
	Sources     map[string]any `db:"sources,json" yaml:"sources,omitempty" json:"sources,omitempty"`
	Extra       map[string]any `db:"extra,json" yaml:",inline" json:"-"`
}

type ProductPipeline struct {
	ProductName  string         `db:"product_name" yaml:"-" json:"-"`
	Name         string         `db:"pipeline_name" yaml:"name" json:"name"`
	Position     int64          `db:"position" yaml:"-" json:"-"`
	Key          []string       `db:"key_columns,json_array" yaml:"key,omitempty" json:"key,omitempty"`
	WindowColumn string         `db:"window_column" yaml:"window_column,omitempty" json:"window_column,omitempty"`
	Hops         []any          `db:"hops,json_array" yaml:"hops,omitempty" json:"hops,omitempty"`
	Extra        map[string]any `db:"extra,json" yaml:",inline" json:"-"`
}

type ProductManifest struct {
	Name            string                  `db:"name" yaml:"name" json:"name"`
	Root            string                  `db:"root" yaml:"root,omitempty" json:"root,omitempty"`
	Customer        string                  `db:"customer" yaml:"customer,omitempty" json:"customer,omitempty"`
	MapCheckout     string                  `db:"map_checkout" yaml:"map_checkout,omitempty" json:"map_checkout,omitempty"`
	Tracker         map[string]any          `db:"tracker,json" yaml:"tracker,omitempty" json:"tracker,omitempty"`
	Repos           []string                `db:"repos,json_array" yaml:"repos" json:"repos"`
	BranchVars      map[string]string       `db:"branch_vars,json" yaml:"branch_vars,omitempty" json:"branch_vars,omitempty"`
	SourceFallbacks []string                `db:"source_fallbacks,json_array" yaml:"source_fallbacks,omitempty" json:"source_fallbacks,omitempty"`
	Services        []string                `db:"services,json_array" yaml:"services" json:"services"`
	Suite           map[string]any          `db:"suite,json" yaml:"suite" json:"suite"`
	Synonyms        map[string]any          `db:"synonyms,json" yaml:"synonyms,omitempty" json:"synonyms,omitempty"`
	Rules           map[string]any          `db:"rules,json" yaml:"rules,omitempty" json:"rules,omitempty"`
	Prompt          map[string]any          `db:"prompt,json" yaml:"prompt,omitempty" json:"prompt,omitempty"`
	RequiresFiles   []any                   `db:"requires_files,json_array" yaml:"requires_files,omitempty" json:"requires_files,omitempty"`
	ExternalHosts   []any                   `db:"external_hosts,json_array" yaml:"external_hosts,omitempty" json:"external_hosts,omitempty"`
	Credentials     map[string]any          `db:"credentials,json" yaml:"credentials,omitempty" json:"credentials,omitempty"`
	Checks          map[string]any          `db:"checks,json" yaml:"checks,omitempty" json:"checks,omitempty"`
	ConfigFiles     []any                   `db:"config_files,json_array" yaml:"config_files,omitempty" json:"config_files,omitempty"`
	Requirements    map[string]any          `db:"requirements,json" yaml:"requirements,omitempty" json:"requirements,omitempty"`
	BackendFlags    map[string]any          `db:"backend_flags,json" yaml:"backend_flags,omitempty" json:"backend_flags,omitempty"`
	Settings        map[string]any          `db:"settings,json" yaml:"settings,omitempty" json:"settings,omitempty"`
	Extra           map[string]any          `db:"extra,json" yaml:",inline" json:"-"`
	UpdatedAt       float64                 `db:"updated_at" yaml:"-" json:"-"`
	Active          int64                   `db:"active" yaml:"-" json:"-"`
	Pipelines       []ProductPipeline       `yaml:"pipelines,omitempty" json:"pipelines,omitempty"`
	Stands          map[string]ProductStand `yaml:"stands,omitempty" json:"stands,omitempty"`
}

var productRequired = []string{"name", "repos", "services", "suite"}

const productMaxBytes = 1 << 20

func productBroken(body []byte) (ProductManifest, []string) {
	var rawMap map[string]any
	if err := yaml.Unmarshal(body, &rawMap); err != nil {
		return ProductManifest{}, []string{"does not parse as YAML: " + err.Error()}
	}
	if rawMap == nil {
		return ProductManifest{}, []string{"is not a mapping"}
	}
	var bad []string
	for _, required := range productRequired {
		if _, ok := rawMap[required]; !ok {
			bad = append(bad, "missing "+required)
		}
	}
	if len(bad) > 0 {
		return ProductManifest{}, bad
	}
	var parsed ProductManifest
	if err := yaml.Unmarshal(body, &parsed); err != nil {
		return ProductManifest{}, []string{"does not decode into product manifest: " + err.Error()}
	}
	parsed.Name = strings.TrimSpace(parsed.Name)
	if parsed.Name == "" {
		return ProductManifest{}, []string{"empty name"}
	}
	return parsed, nil
}

func jsonable(value any) any {
	switch typed := value.(type) {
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
	return value
}

func etagOf(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

func productTableWrites(manifest ProductManifest) []tableWrite {
	manifest.UpdatedAt = float64(time.Now().UnixNano()) / 1e9
	manifest.Active = 1
	standRows := make([]ProductStand, 0, len(manifest.Stands))
	for standName, standSpec := range manifest.Stands {
		standSpec.ProductName = manifest.Name
		standSpec.StandName = standName
		standRows = append(standRows, standSpec)
	}
	pipelineRows := make([]ProductPipeline, 0, len(manifest.Pipelines))
	for position, pipelineSpec := range manifest.Pipelines {
		pipelineSpec.ProductName = manifest.Name
		pipelineSpec.Position = int64(position)
		pipelineRows = append(pipelineRows, pipelineSpec)
	}
	return []tableWrite{
		{
			table:         "products",
			conflictCols:  []string{"name"},
			preStatements: []sqlStatement{{sql: `UPDATE products SET active = 0 WHERE active <> 0`}},
			rows:          manifest,
		},
		{
			table:         "product_stands",
			conflictCols:  []string{"product_name", "stand_name"},
			preStatements: []sqlStatement{{sql: `DELETE FROM product_stands WHERE product_name = ?`, args: []any{manifest.Name}}},
			rows:          standRows,
		},
		{
			table:         "product_pipelines",
			conflictCols:  []string{"product_name", "pipeline_name"},
			preStatements: []sqlStatement{{sql: `DELETE FROM product_pipelines WHERE product_name = ?`, args: []any{manifest.Name}}},
			rows:          pipelineRows,
		},
	}
}

func manifestFromDB(ctx context.Context, manifestName string) (ProductManifest, error) {
	var manifest ProductManifest
	var err error
	if manifestName != "" {
		err = loadObjects(ctx, "products", "name = ?", []any{manifestName}, "", &manifest)
	} else {
		err = loadObjects(ctx, "products", "", nil, "active DESC, updated_at DESC", &manifest)
	}
	if err != nil {
		return ProductManifest{}, err
	}
	var standRows []ProductStand
	if err := loadObjects(ctx, "product_stands", "product_name = ?", []any{manifest.Name}, "", &standRows); err != nil {
		return ProductManifest{}, err
	}
	if len(standRows) > 0 {
		manifest.Stands = make(map[string]ProductStand, len(standRows))
		for _, standRow := range standRows {
			manifest.Stands[standRow.StandName] = standRow
		}
	}
	var pipelineRows []ProductPipeline
	if err := loadObjects(ctx, "product_pipelines", "product_name = ?", []any{manifest.Name}, "position", &pipelineRows); err != nil {
		return ProductManifest{}, err
	}
	manifest.Pipelines = pipelineRows
	return manifest, nil
}

func manifestToYAML(manifest ProductManifest) ([]byte, error) {
	return yaml.Marshal(&manifest)
}

func manifestToMap(manifest ProductManifest) (map[string]any, error) {
	encodedYAML, err := manifestToYAML(manifest)
	if err != nil {
		return nil, err
	}
	var decoded map[string]any
	if err := yaml.Unmarshal(encodedYAML, &decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

func seedProductFromFile(ctx context.Context, path string) string {
	if db == nil || strings.TrimSpace(path) == "" {
		return "no database or product seed path"
	}
	mu.Lock()
	var count int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM products`).Scan(&count)
	mu.Unlock()
	if err != nil {
		return fmt.Sprintf("could not check products table: %v", err)
	}
	if count > 0 {
		return fmt.Sprintf("products table already holds %d manifest(s)", count)
	}
	seedBytes, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return fmt.Sprintf("no seed file at %s (%v)", path, err)
	}
	seedManifest, broken := productBroken(seedBytes)
	if len(broken) > 0 {
		return fmt.Sprintf("not seeding from %s: %s", path, strings.Join(broken, "; "))
	}
	if err := saveTables(ctx, productTableWrites(seedManifest)...); err != nil {
		return fmt.Sprintf("could not seed %q from %s: %v", seedManifest.Name, path, err)
	}
	return fmt.Sprintf("seeded product manifest %q (%d bytes) into database", seedManifest.Name, len(seedBytes))
}

func serveProduct(mux *http.ServeMux) {
	loadManifest := func(w http.ResponseWriter, r *http.Request) (ProductManifest, []byte, bool) {
		if db == nil {
			http.Error(w, "ammit holds no product: database not initialized", http.StatusServiceUnavailable)
			return ProductManifest{}, nil, false
		}
		manifest, err := manifestFromDB(r.Context(), strings.TrimSpace(r.URL.Query().Get("name")))
		if err != nil {
			msg := err.Error()
			if errors.Is(err, sql.ErrNoRows) {
				msg = "no product manifest stored"
			}
			http.Error(w, "ammit holds no product: "+msg, http.StatusServiceUnavailable)
			return ProductManifest{}, nil, false
		}
		encodedYAML, err := manifestToYAML(manifest)
		if err != nil {
			http.Error(w, "could not encode product manifest: "+err.Error(), http.StatusInternalServerError)
			return ProductManifest{}, nil, false
		}
		tag := etagOf(encodedYAML)
		w.Header().Set("ETag", tag)
		if strings.Contains(r.Header.Get("If-None-Match"), tag) {
			w.WriteHeader(http.StatusNotModified)
			return ProductManifest{}, nil, false
		}
		return manifest, encodedYAML, true
	}

	mux.HandleFunc("GET /product.yml", func(w http.ResponseWriter, r *http.Request) {
		_, encodedYAML, ok := loadManifest(w, r)
		if !ok {
			// why: loadManifest already answered the client
			return
		}
		w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
		if _, err := w.Write(encodedYAML); err != nil {
			log.Printf("ammit: product not sent: %v", err)
		}
	})

	mux.HandleFunc("GET /product", func(w http.ResponseWriter, r *http.Request) {
		manifest, _, ok := loadManifest(w, r)
		if !ok {
			// why: loadManifest already answered the client
			return
		}
		decodedMap, err := manifestToMap(manifest)
		if err != nil {
			http.Error(w, "could not convert product manifest: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, jsonable(decodedMap))
	})

	mux.HandleFunc("PUT /product.yml", func(w http.ResponseWriter, r *http.Request) {
		if db == nil {
			http.Error(w, "database not initialized", http.StatusServiceUnavailable)
			return
		}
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
		if err := saveTables(r.Context(), productTableWrites(parsedManifest)...); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("ammit: product %q replaced (%d bytes)", parsedManifest.Name, len(posted))
		w.WriteHeader(http.StatusNoContent)
	})
}
