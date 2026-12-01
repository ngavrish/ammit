package main

import (
	"database/sql"
	"errors"
	"log"
)

// The calls whose error a caller cannot act on still get looked at: a read
// that found no row is the zero value the caller already holds, and anything
// else is written to the log so a broken database or a dropped client is
// seen rather than guessed at.

// settleScan takes the error of a single-row read. No row is the ordinary
// answer and leaves the destination at its zero value.
func settleScan(scanned error) {
	if scanned != nil && !errors.Is(scanned, sql.ErrNoRows) {
		log.Printf("ammit: read failed: %v", scanned)
	}
}

// logExec takes the outcome of a statement whose failure the pipeline carries
// on past.
func logExec(_ sql.Result, executed error) {
	if executed != nil {
		log.Printf("ammit: statement failed: %v", executed)
	}
}

// logWrite takes the outcome of a response write; the client having gone
// away is its only realistic failure and there is nobody left to tell.
func logWrite(_ int, written error) {
	if written != nil {
		log.Printf("ammit: response write failed: %v", written)
	}
}

// logEncode takes the outcome of encoding a response body.
func logEncode(encoded error) {
	if encoded != nil {
		log.Printf("ammit: response encode failed: %v", encoded)
	}
}

// logClose takes the outcome of closing a result set that has been read to
// its end or abandoned.
func logClose(closed error) {
	if closed != nil {
		log.Printf("ammit: closing a result set failed: %v", closed)
	}
}
