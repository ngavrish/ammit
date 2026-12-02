package main

import (
	"log"
	"sync"
)

var skipsNoted sync.Map

func noteSkip(who, reason string) {
	lastReason, spoken := skipsNoted.Load(who)
	if reason != "" && !(spoken && lastReason == reason) {
		skipsNoted.Store(who, reason)
		log.Printf("ammit: %s skipped: %s", who, reason)
	}
}
