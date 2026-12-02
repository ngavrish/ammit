package main

import (
	"log"
	"sync"
)

var skipsNoted sync.Map

func noteSkip(who, reason string) {
	if reason == "" {
		return
	}
	if last, seen := skipsNoted.Load(who); seen && last == reason {
		return
	}
	skipsNoted.Store(who, reason)
	log.Printf("ammit: %s skipped: %s", who, reason)
}
