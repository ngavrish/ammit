package main

import (
	"path/filepath"
	"sort"
	"strconv"
)

// The lab's topology: which stands there are and how to start a run on each.
// It lives in stands.yml, beside limits.yml (AMMIT_STANDS names another
// place), one section per stand:
//
//	docker:
//	  starter: http://orchestrator:8081/api/run   # empty: the stand is off
//	  slots: 1                                    # runs at once
//	  priority: 1                                 # lower is tried first
//	  default: yes                                # runs that name no `where` are this stand's
//	local:
//	  starter: http://host.docker.internal:8091/api/run
//	  where: local                                # sent in the payload, and the tag its runs carry
//
// Nothing in the queue names a stand: it walks this list.
type Stand struct {
	Name     string
	Starter  string
	Slots    float64
	Priority float64
	Where    string // the payload's `where` for a run on this stand; "" sends none
	Default  bool   // owns the runs whose run_start carries no `where`
}

func standsPath() string {
	if p := env("AMMIT_STANDS", ""); p != "" {
		return p
	}
	return filepath.Join(filepath.Dir(env("AMMIT_CONFIG", "/config/limits.yml")), "stands.yml")
}

// loadStands reads the topology fresh, like limits.yml. A stand with an empty
// starter is off and is left out: nothing is sent to it, and no run is
// counted against it.
func loadStands() []Stand {
	conf := loadConfig(standsPath())
	if len(conf) == 0 {
		conf = legacyStands(loadConfig(env("AMMIT_CONFIG", "/config/limits.yml")))
	}
	return standsOf(conf)
}

// legacyStands is the topology as limits.yml's context block used to say it,
// read only while no stands.yml exists, so a deploy of this code does not stop
// the queue. Delete it once every lab has its stands.yml.
func legacyStands(limits Config) Config {
	slots := "1"
	if n, ok := limits.num("queue", "parallel"); ok {
		slots = strconv.FormatFloat(n, 'f', -1, 64)
	}
	return Config{
		"docker": {"starter": limits.str("context", "starter", ""), "slots": slots, "priority": "1", "default": "yes"},
		"local":  {"starter": limits.str("context", "host_starter", ""), "slots": "1", "priority": "2", "where": "local"},
	}
}

func standsOf(conf Config) []Stand {
	var stands []Stand
	for name, section := range conf {
		if section["starter"] == "" {
			continue
		}
		st := Stand{Name: name, Starter: section["starter"], Slots: 1, Where: section["where"]}
		if n, err := strconv.ParseFloat(section["slots"], 64); err == nil {
			st.Slots = n
		}
		if n, err := strconv.ParseFloat(section["priority"], 64); err == nil {
			st.Priority = n
		}
		switch section["default"] {
		case "yes", "true", "1":
			st.Default = true
		}
		stands = append(stands, st)
	}
	sort.Slice(stands, func(i, j int) bool {
		if stands[i].Priority != stands[j].Priority {
			return stands[i].Priority < stands[j].Priority
		}
		return stands[i].Name < stands[j].Name
	})
	return stands
}

// standOfRun is the stand a run belongs to, by the `where` its run_start
// carries: the stand that sends that value, else the default stand.
func standOfRun(stands []Stand, where string) string {
	fallback := ""
	for _, st := range stands {
		if where != "" && st.Where == where {
			return st.Name
		}
		if st.Default {
			fallback = st.Name
		}
	}
	return fallback
}
