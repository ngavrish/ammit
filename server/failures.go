package main

import (
	"database/sql"
	"errors"
	"log"
)

func settleScan(scanned error) {
	if scanned != nil && !errors.Is(scanned, sql.ErrNoRows) {
		log.Printf("ammit: read failed: %v", scanned)
	}
}

func logExec(_ sql.Result, executed error) {
	if executed != nil {
		log.Printf("ammit: statement failed: %v", executed)
	}
}

func logWrite(_ int, written error) {
	if written != nil {
		log.Printf("ammit: response write failed: %v", written)
	}
}

func logEncode(encoded error) {
	if encoded != nil {
		log.Printf("ammit: response encode failed: %v", encoded)
	}
}

func logClose(closed error) {
	if closed != nil {
		log.Printf("ammit: closing a result set failed: %v", closed)
	}
}
