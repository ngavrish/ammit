package main

import (
	_ "embed"
	"strings"
)

//go:embed uPlot.iife.min.js
var uplotJS string

//go:embed uPlot.min.css
var uplotCSS string

//go:embed charts.html
var chartsHTML string

//go:embed charts.css
var chartsCSS string

//go:embed charts.js
var chartsJS string

func chartsPageHTML(active string) string {
	styles := strings.NewReplacer("/*@HEADER_CSS@*/", headerCSS, "/*@FOOTER_CSS@*/", footerCSS).Replace(chartsCSS)
	script := strings.NewReplacer("/*@LIMIT_TITLES@*/", limitTitlesJS(), "/*@PAGES@*/", pagesJSON(),
		"/*@TIME_WORDS@*/", timeWordsJS()).Replace(chartsJS)
	return strings.NewReplacer("/*@STYLES@*/", uplotCSS+styles, "/*@HEADER_HTML@*/", headerHTML(active), "/*@FOOTER_HTML@*/", footerHTML(),
		"/*@UPLOT@*/", uplotJS, "/*@SHELL@*/", headerJS, "/*@SCRIPT@*/", script).Replace(chartsHTML)
}
