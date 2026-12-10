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
}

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
		if section["starter"] == "" {
			continue
		}
		candidate := Stand{Name: standName, Starter: section["starter"], Slots: 1, Tag: section["tag"]}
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
	if len(stands) > 0 && !hasDefaultStand(stands) {
		stands[0].Default = true
	}
	return stands
}

func hasDefaultStand(stands []Stand) bool {
	for _, candidate := range stands {
		if candidate.Default {
			return true
		}
	}
	return false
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
