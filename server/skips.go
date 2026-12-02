package main

import (
	"log"
	"sync"
)

var skipsNoted sync.Map

type skipped string

func (reason skipped) Error() string { return string(reason) }

func noteSkip(who string, outcome error) {
	if outcome != nil {
		if _, spoken := skipsNoted.LoadOrStore(who+"|"+outcome.Error(), true); !spoken {
			log.Printf("ammit: %s skipped: %v", who, outcome)
		}
	}
}
