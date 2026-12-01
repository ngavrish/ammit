package main

import (
	"log"
	"strconv"
	"time"
)

var limitsSeen = map[string]struct{ value, at float64 }{}

func recordLimits(conf Config) {
	now := float64(time.Now().UnixNano()) / 1e9
	for section, settings := range conf {
		switch section {
		case "commands", "actions", "context":
			continue
		}
		for field, setting := range settings {
			number, err := strconv.ParseFloat(setting, 64)
			if err != nil {
				continue
			}
			limitName := section + "." + field

			if last, ok := limitsSeen[limitName]; ok && last.value == number && now-last.at < 60 {
				continue
			}
			mu.Lock()
			_, err = db.Exec("INSERT INTO limits (at, name, value) VALUES (?,?,?)",
				now, limitName, number)
			mu.Unlock()
			if err != nil {
				log.Printf("ammit: could not record limit %s: %v", limitName, err)
				continue
			}
			limitsSeen[limitName] = struct{ value, at float64 }{number, now}
		}
	}
}
