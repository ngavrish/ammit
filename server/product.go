package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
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
	Addresses map[string]any `yaml:"addresses,omitempty" json:"addresses,omitempty"`
	Deploy    string         `yaml:"deploy,omitempty" json:"deploy,omitempty"`
	Disabled  []string       `yaml:"disabled,omitempty" json:"disabled,omitempty"`
	Services  map[string]any `yaml:"services,omitempty" json:"services,omitempty"`
	Access    map[string]any `yaml:"access,omitempty" json:"access,omitempty"`
	Sources   map[string]any `yaml:"sources,omitempty" json:"sources,omitempty"`
	Extra     map[string]any `yaml:",inline" json:"-"`
}

type ProductPipeline struct {
	Name         string         `yaml:"name" json:"name"`
	Key          []string       `yaml:"key,omitempty" json:"key,omitempty"`
	WindowColumn string         `yaml:"window_column,omitempty" json:"window_column,omitempty"`
	Hops         []any          `yaml:"hops,omitempty" json:"hops,omitempty"`
	Extra        map[string]any `yaml:",inline" json:"-"`
}

type ProductManifest struct {
	Name            string                  `yaml:"name" json:"name"`
	Root            string                  `yaml:"root,omitempty" json:"root,omitempty"`
	Customer        string                  `yaml:"customer,omitempty" json:"customer,omitempty"`
	Tracker         map[string]any          `yaml:"tracker,omitempty" json:"tracker,omitempty"`
	Repos           []string                `yaml:"repos" json:"repos"`
	BranchVars      map[string]string       `yaml:"branch_vars,omitempty" json:"branch_vars,omitempty"`
	MapCheckout     string                  `yaml:"map_checkout,omitempty" json:"map_checkout,omitempty"`
	SourceFallbacks []string                `yaml:"source_fallbacks,omitempty" json:"source_fallbacks,omitempty"`
	Services        []string                `yaml:"services" json:"services"`
	Suite           map[string]any          `yaml:"suite" json:"suite"`
	Synonyms        map[string]any          `yaml:"synonyms,omitempty" json:"synonyms,omitempty"`
	Pipelines       []ProductPipeline       `yaml:"pipelines,omitempty" json:"pipelines,omitempty"`
	Rules           map[string]any          `yaml:"rules,omitempty" json:"rules,omitempty"`
	Prompt          map[string]any          `yaml:"prompt,omitempty" json:"prompt,omitempty"`
	RequiresFiles   []any                   `yaml:"requires_files,omitempty" json:"requires_files,omitempty"`
	ExternalHosts   []any                   `yaml:"external_hosts,omitempty" json:"external_hosts,omitempty"`
	Credentials     map[string]any          `yaml:"credentials,omitempty" json:"credentials,omitempty"`
	Checks          map[string]any          `yaml:"checks,omitempty" json:"checks,omitempty"`
	ConfigFiles     []any                   `yaml:"config_files,omitempty" json:"config_files,omitempty"`
	Stands          map[string]ProductStand `yaml:"stands,omitempty" json:"stands,omitempty"`
	Requirements    map[string]any          `yaml:"requirements,omitempty" json:"requirements,omitempty"`
	BackendFlags    map[string]any          `yaml:"backend_flags,omitempty" json:"backend_flags,omitempty"`
	Settings        map[string]any          `yaml:"settings,omitempty" json:"settings,omitempty"`
	Extra           map[string]any          `yaml:",inline" json:"-"`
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

func marshalJSONColumn(value any, emptyFallback string) (string, error) {
	if value == nil {
		return emptyFallback, nil
	}
	encoded, err := json.Marshal(jsonable(value))
	if err != nil {
		return "", err
	}
	encodedText := string(encoded)
	if encodedText == "null" {
		return emptyFallback, nil
	}
	return encodedText, nil
}

func unmarshalJSONColumn(text string, target any) error {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	return json.Unmarshal([]byte(trimmed), target)
}

func etagOf(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

func writeProductDB(ctx context.Context, manifest ProductManifest) error {
	now := float64(time.Now().UnixNano()) / 1e9
	trackerJSON, err := marshalJSONColumn(manifest.Tracker, "{}")
	if err != nil {
		return err
	}
	reposJSON, err := marshalJSONColumn(manifest.Repos, "[]")
	if err != nil {
		return err
	}
	branchVarsJSON, err := marshalJSONColumn(manifest.BranchVars, "{}")
	if err != nil {
		return err
	}
	fallbacksJSON, err := marshalJSONColumn(manifest.SourceFallbacks, "[]")
	if err != nil {
		return err
	}
	servicesJSON, err := marshalJSONColumn(manifest.Services, "[]")
	if err != nil {
		return err
	}
	suiteJSON, err := marshalJSONColumn(manifest.Suite, "{}")
	if err != nil {
		return err
	}
	synonymsJSON, err := marshalJSONColumn(manifest.Synonyms, "{}")
	if err != nil {
		return err
	}
	rulesJSON, err := marshalJSONColumn(manifest.Rules, "{}")
	if err != nil {
		return err
	}
	promptJSON, err := marshalJSONColumn(manifest.Prompt, "{}")
	if err != nil {
		return err
	}
	requiresFilesJSON, err := marshalJSONColumn(manifest.RequiresFiles, "[]")
	if err != nil {
		return err
	}
	externalHostsJSON, err := marshalJSONColumn(manifest.ExternalHosts, "[]")
	if err != nil {
		return err
	}
	credentialsJSON, err := marshalJSONColumn(manifest.Credentials, "{}")
	if err != nil {
		return err
	}
	checksJSON, err := marshalJSONColumn(manifest.Checks, "{}")
	if err != nil {
		return err
	}
	configFilesJSON, err := marshalJSONColumn(manifest.ConfigFiles, "[]")
	if err != nil {
		return err
	}
	requirementsJSON, err := marshalJSONColumn(manifest.Requirements, "{}")
	if err != nil {
		return err
	}
	backendFlagsJSON, err := marshalJSONColumn(manifest.BackendFlags, "{}")
	if err != nil {
		return err
	}
	settingsJSON, err := marshalJSONColumn(manifest.Settings, "{}")
	if err != nil {
		return err
	}
	extraJSON, err := marshalJSONColumn(manifest.Extra, "{}")
	if err != nil {
		return err
	}

	mu.Lock()
	defer mu.Unlock()
	txn, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := txn.ExecContext(ctx, `UPDATE products SET active = 0 WHERE active <> 0`); err != nil {
		_ = txn.Rollback()
		return err
	}
	if _, err := txn.ExecContext(ctx, `
		INSERT INTO products (
			name, root, customer, map_checkout, tracker, repos, branch_vars, source_fallbacks,
			services, suite, synonyms, rules, prompt, requires_files, external_hosts, credentials,
			checks, config_files, requirements, backend_flags, settings, extra, updated_at, active
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT (name) DO UPDATE SET
			root = excluded.root,
			customer = excluded.customer,
			map_checkout = excluded.map_checkout,
			tracker = excluded.tracker,
			repos = excluded.repos,
			branch_vars = excluded.branch_vars,
			source_fallbacks = excluded.source_fallbacks,
			services = excluded.services,
			suite = excluded.suite,
			synonyms = excluded.synonyms,
			rules = excluded.rules,
			prompt = excluded.prompt,
			requires_files = excluded.requires_files,
			external_hosts = excluded.external_hosts,
			credentials = excluded.credentials,
			checks = excluded.checks,
			config_files = excluded.config_files,
			requirements = excluded.requirements,
			backend_flags = excluded.backend_flags,
			settings = excluded.settings,
			extra = excluded.extra,
			updated_at = excluded.updated_at,
			active = 1`,
		manifest.Name, manifest.Root, manifest.Customer, manifest.MapCheckout,
		trackerJSON, reposJSON, branchVarsJSON, fallbacksJSON,
		servicesJSON, suiteJSON, synonymsJSON, rulesJSON, promptJSON, requiresFilesJSON,
		externalHostsJSON, credentialsJSON, checksJSON, configFilesJSON,
		requirementsJSON, backendFlagsJSON, settingsJSON, extraJSON, now); err != nil {
		_ = txn.Rollback()
		return err
	}

	if _, err := txn.ExecContext(ctx, `DELETE FROM product_stands WHERE product_name = ?`, manifest.Name); err != nil {
		_ = txn.Rollback()
		return err
	}
	for standName, standSpec := range manifest.Stands {
		addrJSON, err := marshalJSONColumn(standSpec.Addresses, "{}")
		if err != nil {
			_ = txn.Rollback()
			return err
		}
		disabledJSON, err := marshalJSONColumn(standSpec.Disabled, "[]")
		if err != nil {
			_ = txn.Rollback()
			return err
		}
		standServicesJSON, err := marshalJSONColumn(standSpec.Services, "{}")
		if err != nil {
			_ = txn.Rollback()
			return err
		}
		accessJSON, err := marshalJSONColumn(standSpec.Access, "{}")
		if err != nil {
			_ = txn.Rollback()
			return err
		}
		sourcesJSON, err := marshalJSONColumn(standSpec.Sources, "{}")
		if err != nil {
			_ = txn.Rollback()
			return err
		}
		standExtraJSON, err := marshalJSONColumn(standSpec.Extra, "{}")
		if err != nil {
			_ = txn.Rollback()
			return err
		}
		if _, err := txn.ExecContext(ctx, `
			INSERT INTO product_stands (product_name, stand_name, addresses, deploy, disabled, services, access, sources, extra)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			manifest.Name, standName, addrJSON, standSpec.Deploy, disabledJSON,
			standServicesJSON, accessJSON, sourcesJSON, standExtraJSON); err != nil {
			_ = txn.Rollback()
			return err
		}
	}

	if _, err := txn.ExecContext(ctx, `DELETE FROM product_pipelines WHERE product_name = ?`, manifest.Name); err != nil {
		_ = txn.Rollback()
		return err
	}
	for position, pipelineSpec := range manifest.Pipelines {
		keyJSON, err := marshalJSONColumn(pipelineSpec.Key, "[]")
		if err != nil {
			_ = txn.Rollback()
			return err
		}
		hopsJSON, err := marshalJSONColumn(pipelineSpec.Hops, "[]")
		if err != nil {
			_ = txn.Rollback()
			return err
		}
		pipelineExtraJSON, err := marshalJSONColumn(pipelineSpec.Extra, "{}")
		if err != nil {
			_ = txn.Rollback()
			return err
		}
		if _, err := txn.ExecContext(ctx, `
			INSERT INTO product_pipelines (product_name, pipeline_name, position, key_columns, window_column, hops, extra)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			manifest.Name, pipelineSpec.Name, int64(position), keyJSON,
			pipelineSpec.WindowColumn, hopsJSON, pipelineExtraJSON); err != nil {
			_ = txn.Rollback()
			return err
		}
	}

	return txn.Commit()
}

func readProductDB(ctx context.Context, manifestName string) (ProductManifest, error) {
	mu.Lock()
	defer mu.Unlock()
	var manifest ProductManifest
	var trackerJSON, reposJSON, branchVarsJSON, fallbacksJSON string
	var servicesJSON, suiteJSON, synonymsJSON, rulesJSON, promptJSON string
	var requiresFilesJSON, externalHostsJSON, credentialsJSON, checksJSON, configFilesJSON string
	var requirementsJSON, backendFlagsJSON, settingsJSON, extraJSON string

	const selectCols = `
		SELECT name, root, customer, map_checkout, tracker, repos, branch_vars, source_fallbacks,
		       services, suite, synonyms, rules, prompt, requires_files, external_hosts, credentials,
		       checks, config_files, requirements, backend_flags, settings, extra
		FROM products`
	var row *sql.Row
	if manifestName != "" {
		row = db.QueryRowContext(ctx, selectCols+` WHERE name = ?`, manifestName)
	} else {
		row = db.QueryRowContext(ctx, selectCols+` ORDER BY active DESC, updated_at DESC LIMIT 1`)
	}
	if err := row.Scan(
		&manifest.Name, &manifest.Root, &manifest.Customer, &manifest.MapCheckout,
		&trackerJSON, &reposJSON, &branchVarsJSON, &fallbacksJSON,
		&servicesJSON, &suiteJSON, &synonymsJSON, &rulesJSON, &promptJSON,
		&requiresFilesJSON, &externalHostsJSON, &credentialsJSON, &checksJSON, &configFilesJSON,
		&requirementsJSON, &backendFlagsJSON, &settingsJSON, &extraJSON,
	); err != nil {
		return ProductManifest{}, err
	}
	for _, column := range []struct {
		raw    string
		target any
	}{
		{trackerJSON, &manifest.Tracker},
		{reposJSON, &manifest.Repos},
		{branchVarsJSON, &manifest.BranchVars},
		{fallbacksJSON, &manifest.SourceFallbacks},
		{servicesJSON, &manifest.Services},
		{suiteJSON, &manifest.Suite},
		{synonymsJSON, &manifest.Synonyms},
		{rulesJSON, &manifest.Rules},
		{promptJSON, &manifest.Prompt},
		{requiresFilesJSON, &manifest.RequiresFiles},
		{externalHostsJSON, &manifest.ExternalHosts},
		{credentialsJSON, &manifest.Credentials},
		{checksJSON, &manifest.Checks},
		{configFilesJSON, &manifest.ConfigFiles},
		{requirementsJSON, &manifest.Requirements},
		{backendFlagsJSON, &manifest.BackendFlags},
		{settingsJSON, &manifest.Settings},
		{extraJSON, &manifest.Extra},
	} {
		if err := unmarshalJSONColumn(column.raw, column.target); err != nil {
			return ProductManifest{}, err
		}
	}

	standRows, err := db.QueryContext(ctx, `
		SELECT stand_name, addresses, deploy, disabled, services, access, sources, extra
		FROM product_stands WHERE product_name = ?`, manifest.Name)
	if err != nil {
		return ProductManifest{}, err
	}
	stands := make(map[string]ProductStand)
	for standRows.Next() {
		var standName, addrJSON, disabledJSON, standServicesJSON, accessJSON, sourcesJSON, standExtraJSON string
		var standSpec ProductStand
		if err := standRows.Scan(
			&standName, &addrJSON, &standSpec.Deploy, &disabledJSON,
			&standServicesJSON, &accessJSON, &sourcesJSON, &standExtraJSON,
		); err != nil {
			closeRows(standRows)
			return ProductManifest{}, err
		}
		for _, column := range []struct {
			raw    string
			target any
		}{
			{addrJSON, &standSpec.Addresses},
			{disabledJSON, &standSpec.Disabled},
			{standServicesJSON, &standSpec.Services},
			{accessJSON, &standSpec.Access},
			{sourcesJSON, &standSpec.Sources},
			{standExtraJSON, &standSpec.Extra},
		} {
			if err := unmarshalJSONColumn(column.raw, column.target); err != nil {
				closeRows(standRows)
				return ProductManifest{}, err
			}
		}
		stands[standName] = standSpec
	}
	if err := standRows.Err(); err != nil {
		closeRows(standRows)
		return ProductManifest{}, err
	}
	closeRows(standRows)
	if len(stands) > 0 {
		manifest.Stands = stands
	}

	pipelineRows, err := db.QueryContext(ctx, `
		SELECT pipeline_name, key_columns, window_column, hops, extra
		FROM product_pipelines WHERE product_name = ? ORDER BY position`, manifest.Name)
	if err != nil {
		return ProductManifest{}, err
	}
	var pipelines []ProductPipeline
	for pipelineRows.Next() {
		var keyJSON, hopsJSON, pipelineExtraJSON string
		var pipelineSpec ProductPipeline
		if err := pipelineRows.Scan(
			&pipelineSpec.Name, &keyJSON, &pipelineSpec.WindowColumn, &hopsJSON, &pipelineExtraJSON,
		); err != nil {
			closeRows(pipelineRows)
			return ProductManifest{}, err
		}
		for _, column := range []struct {
			raw    string
			target any
		}{
			{keyJSON, &pipelineSpec.Key},
			{hopsJSON, &pipelineSpec.Hops},
			{pipelineExtraJSON, &pipelineSpec.Extra},
		} {
			if err := unmarshalJSONColumn(column.raw, column.target); err != nil {
				closeRows(pipelineRows)
				return ProductManifest{}, err
			}
		}
		pipelines = append(pipelines, pipelineSpec)
	}
	if err := pipelineRows.Err(); err != nil {
		closeRows(pipelineRows)
		return ProductManifest{}, err
	}
	closeRows(pipelineRows)
	manifest.Pipelines = pipelines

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
	if err := writeProductDB(ctx, seedManifest); err != nil {
		return fmt.Sprintf("could not seed %q from %s: %v", seedManifest.Name, path, err)
	}
	return fmt.Sprintf("seeded product manifest %q (%d bytes) into database", seedManifest.Name, len(seedBytes))
}

func serveProduct(mux *http.ServeMux, path string) {
	loadManifest := func(w http.ResponseWriter, r *http.Request) (ProductManifest, []byte, bool) {
		var manifest ProductManifest
		var err error
		if db != nil {
			manifest, err = readProductDB(r.Context(), strings.TrimSpace(r.URL.Query().Get("name")))
		} else {
			fileBytes, readErr := os.ReadFile(filepath.Clean(path))
			if readErr != nil {
				http.Error(w, "ammit holds no product: "+readErr.Error(), http.StatusServiceUnavailable)
				return ProductManifest{}, nil, false
			}
			var broken []string
			manifest, broken = productBroken(fileBytes)
			if len(broken) > 0 {
				http.Error(w, "the product ammit holds is broken: "+strings.Join(broken, "; "), http.StatusInternalServerError)
				return ProductManifest{}, nil, false
			}
		}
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
		if db != nil {
			if err := writeProductDB(r.Context(), parsedManifest); err != nil {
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
		log.Printf("ammit: product %q replaced (%d bytes)", parsedManifest.Name, len(posted))
		w.WriteHeader(http.StatusNoContent)
	})
}
