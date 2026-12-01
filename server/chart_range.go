package main

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	drawFn   = regexp.MustCompile(`function (draw[A-Z]\w*)\(`)
	xRange   = regexp.MustCompile(`x:\{time:true,\s*range:`)
	limScale = regexp.MustCompile(`lim:\{from:"y",\s*range:`)

	timeAxis  = regexp.MustCompile(`payload\.from|payload\.to|time:true|windowMs\(`)
	rowReader = "rowsOf("
)

func chartStartsWhereItsDataDoes(page string) error {

	if ranges := len(xRange.FindAllString(page, -1)); ranges != 1 {
		return fmt.Errorf("the page decides its time range in %d places; the "+
			"rule is one place, on the way in", ranges)
	}
	rangeText := rangeBody(page)
	if rangeText == "" {
		return fmt.Errorf("the time range function has no body to read")
	}

	for _, want := range []struct{ frag, why string }{
		{"Math.max(", "the range must start at the later of the data and the window"},
		{"Math.min(", "the range must end at the earlier of the data and the window"},
	} {
		if !strings.Contains(rangeText, want.frag) {
			return fmt.Errorf("the time range does not clip: %s", want.why)
		}
	}

	if !limScale.MatchString(page) {
		return fmt.Errorf("a reference line shares the value axis - it must " +
			"ride a scale of its own or it stretches the chart to reach it")
	}

	var stray []string
	for _, match := range drawFn.FindAllStringSubmatchIndex(page, -1) {
		drawName := page[match[2]:match[3]]
		drawBody := functionBody(page, match[0])
		if !timeAxis.MatchString(drawBody) {
			continue
		}
		if !strings.Contains(drawBody, rowReader) {
			stray = append(stray, drawName)
		}
	}
	if len(stray) > 0 {
		return fmt.Errorf("%s draws against time and reads its rows its own "+
			"way - a chart kind the rule does not reach is a chart kind that "+
			"starts where the window does", strings.Join(stray, ", "))
	}
	return nil
}

func rangeBody(page string) string {
	rangeAt := xRange.FindStringIndex(page)
	if rangeAt == nil {
		return ""
	}
	end := strings.Index(page[rangeAt[1]:], "}}")
	if end < 0 {
		return ""
	}
	return page[rangeAt[1] : rangeAt[1]+end]
}

func functionBody(page string, at int) string {
	open := strings.Index(page[at:], "{")
	if open < 0 {
		return ""
	}
	depth, pos := 0, at+open
	for ; pos < len(page); pos++ {
		switch page[pos] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return page[at : pos+1]
			}
		}
	}
	return page[at:]
}
