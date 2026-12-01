package main

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"
)

var (
	cdPrefix = regexp.MustCompile(`^\s*cd\s+\S+\s*&&\s*`)
	spaces   = regexp.MustCompile(`\s+`)

	ourTool = regexp.MustCompile(`(?:^|[\s|;&])(?:python3?\s+)?(?:/engine/tools/|bash\s+/engine/tools/)([\w.-]+)`)

	searchCmd = regexp.MustCompile(`(?:^|[|;&]\s*|\s)(grep|rg|ack|find|locate)\b`)
	testCmd   = regexp.MustCompile(`(?:^|[|;&]\s*|\s)(behave|pytest|npm\s+test|run_scenarios)\b`)
	readCmd   = regexp.MustCompile(`^(cat|less|more|wc|head|tail|sed\s+-n)\b`)

	firstPath = regexp.MustCompile(`(/[\w./+-]{2,})`)
	devNull   = regexp.MustCompile(`^/dev/`)

	inlineOpen = regexp.MustCompile(`open\(\s*['"]([^'"]+)['"]`)

	intoPath = regexp.MustCompile(`--into\s+([^\s<>|;&]+)`)
	redirect = regexp.MustCompile(`(?:^|[^<>0-9&])>{1,2}\s*([^\s<>|;&]+)`)
	teePath  = regexp.MustCompile(`(?:^|[\s|;&])tee\s+(?:-a\s+)?([^\s<>|;&]+)`)
)

func classify(tool string, input map[string]any) (kind, target, signature string) {
	str := func(k string) string {
		if inputText, ok := input[k].(string); ok {
			return strings.TrimSpace(inputText)
		}
		return ""
	}
	switch {
	case tool == "Read":
		filePath := str("file_path")
		window := ""
		if offset, ok := input["offset"]; ok {
			offsetJSON, _ := json.Marshal(offset)
			window = "@" + string(offsetJSON)
		}
		return "read", filePath, "Read " + filePath + window
	case tool == "Write" || tool == "Edit" || tool == "NotebookEdit":
		filePath := str("file_path")
		return "write", filePath, tool + " " + filePath
	case tool == "Grep":
		pattern := str("pattern")
		return "search", pattern, "Grep " + pattern + " " + str("path")
	case tool == "Glob":
		return "search", str("pattern"), "Glob " + str("pattern")
	case strings.HasPrefix(tool, "mcp__"):
		inputJSON, _ := json.Marshal(input)
		return "map", tool, tool + " " + string(inputJSON)
	case tool == "Bash":
		cmd := spaces.ReplaceAllString(cdPrefix.ReplaceAllString(str("command"), ""), " ")
		return bashKind(cmd)
	}
	inputJSON, _ := json.Marshal(input)
	return "other", tool, tool + " " + string(inputJSON)
}

func bashKind(cmd string) (kind, target, signature string) {
	sig := cmd
	if len(sig) > 400 {
		sig = sig[:400]
	}
	if match := intoPath.FindStringSubmatch(cmd); match != nil && ourTool.MatchString(cmd) {
		return "write", match[1], sig
	}
	if match := ourTool.FindStringSubmatch(cmd); match != nil {
		return "cli", match[1], sig
	}
	if match := redirect.FindStringSubmatch(cmd); match != nil && !devNull.MatchString(match[1]) {
		return "write", match[1], sig
	}
	if match := teePath.FindStringSubmatch(cmd); match != nil && !devNull.MatchString(match[1]) {
		return "write", match[1], sig
	}
	if strings.Contains(cmd, "where-are-we") {
		return "map", "where-are-we", sig
	}
	if testCmd.MatchString(cmd) {
		return "test", firstOf(cmd, "tests"), sig
	}
	if searchCmd.MatchString(cmd) {
		return "search", firstOf(cmd, "repository"), sig
	}
	if readCmd.MatchString(cmd) {
		return "read", firstOf(cmd, ""), sig
	}
	if match := inlineOpen.FindStringSubmatch(cmd); match != nil {
		return "read", match[1], sig
	}
	program := cmd
	if space := strings.IndexAny(program, " \t"); space > 0 {
		program = program[:space]
	}
	return "other", path.Base(program), sig
}

func firstOf(cmd, fallback string) string {
	for _, match := range firstPath.FindAllStringSubmatch(cmd, 8) {
		if !devNull.MatchString(match[1]) {
			return match[1]
		}
	}
	return fallback
}
