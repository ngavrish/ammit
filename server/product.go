package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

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

func serveProduct(mux *http.ServeMux, path string) {
	read := func(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
		stored, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			http.Error(w, "ammit holds no product: "+err.Error(), http.StatusServiceUnavailable)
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
		if _, broken := productBroken(posted); len(broken) > 0 {
			http.Error(w, "refused, this is not a product:\n"+strings.Join(broken, "\n"), http.StatusBadRequest)
			return
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := os.WriteFile(path, posted, 0o600); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("ammit: product replaced (%d bytes)", len(posted))
		w.WriteHeader(http.StatusNoContent)
	})
}
