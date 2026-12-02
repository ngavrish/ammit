package main

import (
	"log"
	"sync"
)

var skipsNoted sync.Map

type skipped string

func (reason skipped) Error() string { return string(reason) }

func noteSkip(who string, outcome error) {
	if outcome == nil {
		return
	}
	lastOutcome, spoken := skipsNoted.Load(who)
	if !spoken || lastOutcome != outcome.Error() {
		skipsNoted.Store(who, outcome.Error())
		log.Printf("ammit: %s skipped: %v", who, outcome)
	}
}
