package main

import (
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

func env(key, fallback string) string {
	if envValue := os.Getenv(key); envValue != "" {
		return envValue
	}
	return fallback
}

type Config map[string]map[string]string

func cutComment(line string) (string, string) {
	for pos := 0; pos < len(line); pos++ {
		if line[pos] != '#' {
			continue
		}
		if pos == 0 || line[pos-1] == ' ' || line[pos-1] == '\t' {
			return line[:pos], line[pos:]
		}
	}
	return line, ""
}

func unquote(value string) string {
	if len(value) >= 2 {
		first, last := value[0], value[len(value)-1]
		if first == '"' && last == '"' {
			return value[1 : len(value)-1]
		}

		if first == '\'' && last == '\'' {
			return strings.ReplaceAll(value[1:len(value)-1], "''", "'")
		}
	}
	return value
}

func anchored(value string, anchors map[string]string) string {
	if strings.HasPrefix(value, "&") {
		anchor, anchoredValue, hasValue := strings.Cut(value[1:], " ")
		if !hasValue {
			return value
		}
		anchoredValue = strings.TrimSpace(anchoredValue)
		anchors[anchor] = anchoredValue
		return anchoredValue
	}
	if strings.HasPrefix(value, "*") {
		if anchoredValue, ok := anchors[strings.TrimSpace(value[1:])]; ok {
			return anchoredValue
		}
	}
	return value
}

func loadConfig(path string) Config {
	limitsYAML, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return Config{}
	}
	return withEnvLimits(parseLimits(string(limitsYAML)), os.LookupEnv)
}

var envReference = regexp.MustCompile(`^\$\{([A-Z][A-Z0-9_]*)\}$`)

var envReferenceMissing sync.Map

func withEnvLimits(conf Config, lookUp func(string) (string, bool)) Config {
	for _, fields := range conf {
		for field, setting := range fields {
			reference := envReference.FindStringSubmatch(setting)
			if reference == nil {
				continue
			}
			envValue, isSet := lookUp(reference[1])
			if !isSet || envValue == "" {
				if _, alreadyLogged := envReferenceMissing.LoadOrStore(reference[1], true); !alreadyLogged {
					log.Printf("ammit: limits: %s reads %s, which is not set here - no value, so no limit", field, reference[1])
				}
				envValue = ""
			}
			fields[field] = envValue
		}
	}
	return conf
}

func indentOf(line string) int {
	return len(line) - len(strings.TrimLeft(line, " \t"))
}

func parseLimits(raw string) Config {
	conf := Config{}
	section := ""
	anchors := map[string]string{}
	lines := strings.Split(raw, "\n")
	for lineIndex := 0; lineIndex < len(lines); lineIndex++ {
		code, _ := cutComment(lines[lineIndex])
		if strings.TrimSpace(code) == "" {
			continue
		}
		if !strings.HasPrefix(code, " ") && !strings.HasPrefix(code, "\t") {
			section = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(code), ":"))
			conf[section] = map[string]string{}
			continue
		}
		if section == "" {
			continue
		}
		field, setting, hasColon := strings.Cut(strings.TrimSpace(code), ":")
		if !hasColon {
			continue
		}
		setting = strings.TrimSpace(setting)
		switch setting {
		case ">", ">-", "|", "|-":

			own := indentOf(code)
			var body []string
			for lineIndex+1 < len(lines) {
				next := lines[lineIndex+1]
				if strings.TrimSpace(next) != "" && indentOf(next) <= own {
					break
				}
				body = append(body, strings.TrimSpace(next))
				lineIndex++
			}
			for len(body) > 0 && body[len(body)-1] == "" {
				body = body[:len(body)-1]
			}
			sep := " "
			if setting[0] == '|' {
				sep = "\n"
			}
			conf[section][strings.TrimSpace(field)] = strings.Join(body, sep)
			continue
		}
		conf[section][strings.TrimSpace(field)] = anchored(unquote(setting), anchors)
	}
	return conf
}

func (c Config) num(section, key string) (float64, bool) {
	setting, ok := c[section][key]
	if !ok {
		return 0, false
	}
	number, err := strconv.ParseFloat(setting, 64)
	if err != nil || number == 0 {
		return 0, false
	}
	return number, true
}

func (c Config) numFor(section, key, scope string) (float64, bool) {
	if scope != "" {
		if scoped, ok := c.num(section, key+"."+scope); ok {
			return scoped, true
		}
	}
	return c.num(section, key)
}

func handsOff(c Config) bool {
	switch strings.ToLower(c.str("actions", "enforce", "on")) {
	case "on", "yes", "true", "1":
		return false
	}
	return true
}

func (c Config) str(section, key, fallback string) string {
	if setting, ok := c[section][key]; ok && setting != "" {
		return setting
	}
	return fallback
}
