package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var timeWords = map[string]string{
	"millisecond": "millisecond", "milliseconds": "milliseconds",
	"second": "second", "seconds": "seconds",
	"minute": "minute", "minutes": "minutes",
	"hour": "hour", "hours": "hours",
	"day": "day", "days": "days",
}

func timeWordsJS() string {
	encoded, _ := json.Marshal(timeWords)
	return string(encoded)
}

var abbreviations = regexp.MustCompile(`"\s?(h|m|s|d|hr|hrs|min|mins|sec|secs)"`)

func axisTimeIsSpelledOut(page string) error {
	for unit, word := range timeWords {
		if len(word) < 3 || abbreviations.MatchString(`"`+word+`"`) {
			return fmt.Errorf("timeWords[%q] = %q is an abbreviation", unit, word)
		}
	}
	start := strings.Index(page, "function dur(")
	if start < 0 {
		return fmt.Errorf("the page has no dur() formatter")
	}
	end := strings.Index(page[start:], "\n}")
	if end < 0 {
		return fmt.Errorf("dur() does not end")
	}
	formatter := page[start : start+end]
	if !strings.Contains(formatter, "TIME_WORDS") {
		return fmt.Errorf("dur() does not take its words from TIME_WORDS")
	}
	if abbreviation := abbreviations.FindString(formatter); abbreviation != "" {
		return fmt.Errorf("dur() writes a unit of time as %s", abbreviation)
	}

	outside := page[:start] + page[start+end:]
	for _, span := range abbreviations.FindAllStringIndex(outside, -1) {
		context := nearby(outside, span[0])

		if !glued.MatchString(context) || !clockwork.MatchString(context) {
			continue
		}
		return fmt.Errorf("a time label outside dur() writes a unit as %s: %s",
			outside[span[0]:span[1]], context)
	}
	return nil
}

var glued = regexp.MustCompile(`\+\s*"\s?(h|m|s|d|hr|hrs|min|mins|sec|secs)"`)
var clockwork = regexp.MustCompile(
	`/\s*(?:60|1000|3600|86400)|Math\.(?:floor|round)|%\s*60|` +
		`\b(?:sec|secs|seconds?|min|mins|minutes?|hours?|days?|elapsed|` +
		`duration|took|age|ago)\b`)

func nearby(text string, at int) string {
	from := strings.LastIndex(text[:at], "\n") + 1
	lineEnd := strings.Index(text[at:], "\n")
	if lineEnd < 0 {
		lineEnd = len(text) - at
	}
	return strings.TrimSpace(text[from : at+lineEnd])
}
