package main

import (
	"path/filepath"
	"sort"
	"strconv"
)

type Stand struct {
	Name     string
	Starter  string
	Slots    float64
	Priority float64
	Tag      string
	Default  bool
	Context  map[string]string
}

var standSettings = map[string]bool{"slots": true, "priority": true, "tag": true, "default": true}

func standsPath() string {
	if path := env("AMMIT_STANDS", ""); path != "" {
		return path
	}
	return filepath.Join(filepath.Dir(env("AMMIT_CONFIG", "/config/limits.yml")), "stands.yml")
}

func loadStands() []Stand {
	conf := loadConfig(standsPath())
	if len(conf) == 0 {
		conf = legacyStands(loadConfig(env("AMMIT_CONFIG", "/config/limits.yml")))
	}
	return standsOf(conf)
}

func legacyStands(limits Config) Config {
	slots := "1"
	if count, ok := limits.num("queue", "parallel"); ok {
		slots = strconv.FormatFloat(count, 'f', -1, 64)
	}
	return Config{
		"docker": {"starter": limits.str("context", "starter", ""), "slots": slots, "priority": "1", "default": "yes"},
		"local":  {"starter": limits.str("context", "host_starter", ""), "slots": "1", "priority": "2", "tag": "local"},
	}
}

func standsOf(conf Config) []Stand {
	stands := make([]Stand, 0, len(conf))
	for standName, section := range conf {
		candidate := Stand{Name: standName, Starter: section["starter"], Slots: 1, Tag: section["tag"],
			Context: map[string]string{}}
		for field, fieldValue := range section {
			if !standSettings[field] {
				candidate.Context[field] = fieldValue
			}
		}
		if count, err := strconv.ParseFloat(section["slots"], 64); err == nil {
			candidate.Slots = count
		}
		if count, err := strconv.ParseFloat(section["priority"], 64); err == nil {
			candidate.Priority = count
		}
		switch section["default"] {
		case "yes", "true", "1":
			candidate.Default = true
		}
		stands = append(stands, candidate)
	}
	sort.Slice(stands, func(i, j int) bool {
		if stands[i].Priority != stands[j].Priority {
			return stands[i].Priority < stands[j].Priority
		}
		return stands[i].Name < stands[j].Name
	})
	return stands
}

func standOfRun(stands []Stand, runTag string) string {
	fallback := ""
	for _, candidate := range stands {
		if runTag != "" && candidate.Tag == runTag {
			return candidate.Name
		}
		if candidate.Default {
			fallback = candidate.Name
		}
	}
	return fallback
}

func runStand(run string) Stand {
	var runTag string
	mu.Lock()
	settleScan(db.QueryRow(`SELECT coalesce(max(`+whereOf("payload")+`), '') FROM events
	               WHERE run = ? AND kind = 'run_start'`, run).Scan(&runTag))
	mu.Unlock()
	stands := loadStands()
	return standByName(stands, standOfRun(stands, runTag))
}

func contextOf(conf Config, run string) map[string]string {
	merged := make(map[string]string, len(conf["context"]))
	for field, fieldValue := range conf["context"] {
		merged[field] = fieldValue
	}
	if run == "" {
		return merged
	}
	for field, fieldValue := range runStand(run).Context {
		merged[field] = fieldValue
	}
	return merged
}
