//go:build !sealed

package statestore

import (
	"database/sql"
	"errors"
)

const Embedded = false

func Open(string) (*sql.DB, *sql.DB, error) {
	return nil, nil, errors.New("statestore: this build keeps the record in Postgres")
}

func Migrate(*sql.DB, ...string) error {
	return errors.New("statestore: this build keeps the record in Postgres")
}

func Translate(q string) string { return q }

func UniqueViolation(error) bool { return false }

func Label() string { return "" }
