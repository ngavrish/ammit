package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/ngavrish/ammit/adapters/statestore"
)

type DB struct{ *sql.DB }

type Tx struct{ *sql.Tx }

func (d *DB) Exec(q string, args ...any) (sql.Result, error) {
	return d.DB.Exec(rebind(q), clean(args)...) //nolint:noctx // the callers' choice, as before
}
func (d *DB) Query(q string, args ...any) (*sql.Rows, error) {
	return d.DB.Query(rebind(q), clean(args)...) //nolint:noctx // the callers' choice, as before
}
func (d *DB) QueryRow(q string, args ...any) *sql.Row {
	return d.DB.QueryRow(rebind(q), clean(args)...) //nolint:noctx // the callers' choice, as before
}
func (d *DB) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return d.DB.ExecContext(ctx, rebind(q), clean(args)...)
}
func (d *DB) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return d.DB.QueryContext(ctx, rebind(q), clean(args)...)
}
func (d *DB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return d.DB.QueryRowContext(ctx, rebind(q), clean(args)...)
}
func (d *DB) Begin() (*Tx, error) {
	txn, err := d.DB.Begin() //nolint:noctx // the callers' choice, as before
	if err != nil {
		return nil, err
	}
	return &Tx{txn}, nil
}
func (d *DB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*Tx, error) {
	txn, err := d.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &Tx{txn}, nil
}

func (t *Tx) Exec(q string, args ...any) (sql.Result, error) {
	return t.Tx.Exec(rebind(q), clean(args)...) //nolint:noctx // the callers' choice, as before
}
func (t *Tx) Query(q string, args ...any) (*sql.Rows, error) {
	return t.Tx.Query(rebind(q), clean(args)...) //nolint:noctx // the callers' choice, as before
}
func (t *Tx) QueryRow(q string, args ...any) *sql.Row {
	return t.Tx.QueryRow(rebind(q), clean(args)...) //nolint:noctx // the callers' choice, as before
}
func (t *Tx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return t.Tx.ExecContext(ctx, rebind(q), clean(args)...)
}
func (t *Tx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return t.Tx.QueryContext(ctx, rebind(q), clean(args)...)
}
func (t *Tx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return t.Tx.QueryRowContext(ctx, rebind(q), clean(args)...)
}

func rebind(q string) string {

	if statestore.Embedded {
		return statestore.Translate(q)
	}
	if !strings.Contains(q, "?") {
		return q
	}
	var b strings.Builder
	b.Grow(len(q) + 16)
	placeholder := 0
	for pos := 0; pos < len(q); pos++ {
		char := q[pos]
		switch {
		case char == '\'' || char == '"':
			quoteEnd := pos + 1
			for quoteEnd < len(q) {
				if q[quoteEnd] == char {
					if quoteEnd+1 < len(q) && q[quoteEnd+1] == char {
						quoteEnd += 2
						continue
					}
					break
				}
				quoteEnd++
			}
			if quoteEnd >= len(q) {
				quoteEnd = len(q) - 1
			}
			b.WriteString(q[pos : quoteEnd+1])
			pos = quoteEnd
		case char == '-' && pos+1 < len(q) && q[pos+1] == '-':
			lineEnd := strings.IndexByte(q[pos:], '\n')
			if lineEnd < 0 {
				b.WriteString(q[pos:])
				return b.String()
			}
			b.WriteString(q[pos : pos+lineEnd])
			pos += lineEnd - 1
		case char == '?':
			digitsEnd := pos + 1
			for digitsEnd < len(q) && q[digitsEnd] >= '0' && q[digitsEnd] <= '9' {
				digitsEnd++
			}
			if digitsEnd > pos+1 {
				b.WriteString("$" + q[pos+1:digitsEnd])
				pos = digitsEnd - 1
			} else {
				placeholder++
				b.WriteString("$" + strconv.Itoa(placeholder))
			}
		default:
			b.WriteByte(char)
		}
	}
	return b.String()
}

func clean(args []any) []any {
	for index, arg := range args {
		if str, ok := arg.(string); ok && strings.IndexByte(str, 0) >= 0 {
			args[index] = strings.ReplaceAll(str, "\x00", "�")
		}
	}
	return args
}

func noNUL(v any) any {
	switch typed := v.(type) {
	case string:
		if strings.IndexByte(typed, 0) >= 0 {
			return strings.ReplaceAll(typed, "\x00", "�")
		}
		return typed
	case map[string]any:
		for field, fieldValue := range typed {
			typed[field] = noNUL(fieldValue)
		}
		return typed
	case event:
		for field, fieldValue := range typed {
			typed[field] = noNUL(fieldValue)
		}
		return typed
	case []any:
		for index, member := range typed {
			typed[index] = noNUL(member)
		}
		return typed
	}
	return v
}

func sqlCell(v any, dbType string) any {
	switch dbType {
	case "NUMERIC":
		var s string
		switch typed := v.(type) {
		case string:
			s = typed
		case []byte:
			s = string(typed)
		default:
			return v
		}
		if whole, err := strconv.ParseInt(s, 10, 64); err == nil {
			return whole
		}
		if number, err := strconv.ParseFloat(s, 64); err == nil {
			if number == float64(int64(number)) && !strings.ContainsAny(s, "eE") && len(s) < 19 {
				return int64(number)
			}
			return number
		}
		return s
	case "BOOL":
		if flag, ok := v.(bool); ok {
			if flag {
				return int64(1)
			}
			return int64(0)
		}
	case "JSON", "JSONB":
		var raw []byte
		switch typed := v.(type) {
		case []byte:
			raw = typed
		case string:
			raw = []byte(typed)
		default:
			return v
		}
		return jsonCell(raw)
	}
	if cellBytes, ok := v.([]byte); ok {
		return string(cellBytes)
	}
	return v
}

func jsonCell(raw []byte) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var x any
	if err := dec.Decode(&x); err != nil {
		return string(raw)
	}
	switch decoded := x.(type) {
	case nil:
		return nil
	case bool:
		if decoded {
			return int64(1)
		}
		return int64(0)
	case json.Number:
		if whole, err := decoded.Int64(); err == nil {
			return whole
		}
		if number, err := decoded.Float64(); err == nil {
			return number
		}
		return decoded.String()
	case string:
		return decoded
	}
	encoded, err := json.Marshal(x)
	if err != nil {
		return string(raw)
	}
	return string(encoded)
}

func scanCells(rows *sql.Rows, types []string) ([]any, error) {
	cells := make([]any, len(types))
	holders := make([]any, len(types))
	for index := range cells {
		holders[index] = &cells[index]
	}
	if err := rows.Scan(holders...); err != nil {
		return nil, err
	}
	for index := range cells {
		cells[index] = sqlCell(cells[index], types[index])
	}
	return cells, nil
}

func columnTypes(rows *sql.Rows) []string {
	cts, err := rows.ColumnTypes()
	if err != nil {
		return nil
	}
	types := make([]string, len(cts))
	for index, colType := range cts {
		types[index] = colType.DatabaseTypeName()
	}
	return types
}

func pgConfig(dsn string) (*pgx.ConnConfig, error) {
	if dsn == "" {
		return nil, errors.New("AMMIT_DSN is not set: ammit keeps its record in Postgres")
	}
	pgConf, err := pgx.ParseConfig(dsn)
	if err != nil {

		return nil, errors.New("AMMIT_DSN is not a Postgres connection string")
	}
	if pgConf.Password != "" {
		return nil, errors.New("AMMIT_DSN carries a password: the password comes from Vault " +
			"(AMMIT_PG_VAULT), never from the environment")
	}
	if path := os.Getenv("AMMIT_PG_VAULT"); path != "" {
		vaultKey := env("AMMIT_PG_VAULT_KEY", "POSTGRES_PASSWORD")
		var pw string
		var verr error

		for try := 0; try < 30; try++ {
			if pw, verr = vaultValue(path, vaultKey); verr == nil {
				break
			}
			if try == 0 {
				log.Printf("ammit: waiting for Vault: %v", verr)
			}
			time.Sleep(2 * time.Second)
		}
		if verr != nil {
			return nil, verr
		}
		pgConf.Password = pw
	}
	if pgConf.RuntimeParams == nil {
		pgConf.RuntimeParams = map[string]string{}
	}
	pgConf.RuntimeParams["application_name"] = "ammit"
	return pgConf, nil
}

func dbLabel(dsn string) string {
	if statestore.Embedded {
		return statestore.Label()
	}
	pgConf, err := pgx.ParseConfig(dsn)
	if err != nil {
		return "postgres"
	}
	return fmt.Sprintf("postgres://%s:%d/%s", pgConf.Host, pgConf.Port, pgConf.Database)
}

func vaultValue(path, key string) (string, error) {
	addr, token := os.Getenv("VAULT_ADDR"), os.Getenv("SUT_VAULT_TOKEN")
	if addr == "" || token == "" {
		return "", errors.New("AMMIT_PG_VAULT is set but VAULT_ADDR or SUT_VAULT_TOKEN is not")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimSuffix(addr, "/")+"/v1/sut/data/"+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Vault-Token", token)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("no answer from Vault for sut/%s", path)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("no sut/%s in Vault (HTTP %d)", path, resp.StatusCode)
	}
	var out struct {
		Data struct {
			Data struct {
				Content string `json:"content"`
			} `json:"data"`
		} `json:"data"`
	}
	if json.Unmarshal(respBody, &out) != nil || out.Data.Data.Content == "" {
		return "", fmt.Errorf("the Vault secret sut/%s has no content", path)
	}
	for _, envLine := range strings.Split(out.Data.Data.Content, "\n") {
		envName, envValue, ok := strings.Cut(strings.TrimSpace(envLine), "=")
		if ok && strings.TrimSpace(envName) == key {
			return envValue, nil
		}
	}
	return "", fmt.Errorf("the Vault secret sut/%s has no %s line", path, key)
}

func openPools(dsn string) (*DB, *DB, error) {
	if statestore.Embedded {
		writer, reader, err := statestore.Open(strings.TrimSuffix(env("AMMIT_DATA", "/data"), "/"))
		if err != nil {
			return nil, nil, err
		}
		return &DB{writer}, &DB{reader}, nil
	}
	pgConf, err := pgConfig(dsn)
	if err != nil {
		return nil, nil, err
	}
	writer := stdlib.OpenDB(*pgConf)
	writer.SetMaxOpenConns(8)
	writer.SetConnMaxIdleTime(5 * time.Minute)
	rcfg := pgConf.Copy()
	rcfg.RuntimeParams["default_transaction_read_only"] = "on"
	rcfg.RuntimeParams["application_name"] = "ammit-read"
	reader := stdlib.OpenDB(*rcfg)
	reader.SetMaxOpenConns(4)
	reader.SetConnMaxIdleTime(5 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		if err = writer.PingContext(ctx); err == nil || ctx.Err() != nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("no answer from Postgres at %s:%d/%s: %w",
			pgConf.Host, pgConf.Port, pgConf.Database, err)
	}
	return &DB{writer}, &DB{reader}, nil
}

func readOnly(ctx context.Context, q string, each func(*sql.Rows) error) error {
	txn, err := readDB.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = txn.Rollback() }()
	queried, err := txn.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer func() { _ = queried.Close() }()
	if err := each(queried); err != nil {
		return err
	}
	return queried.Err()
}

type saveTarget struct {
	table         string
	conflictCols  []string
	preStatements []sqlStatement
}

type sqlStatement struct {
	sql  string
	args []any
}

type dbColumn struct {
	fieldIndex int
	columnName string
	jsonEmpty  string
}

type dbRelation struct {
	fieldIndex   int
	elemType     reflect.Type
	isMap        bool
	table        string
	fkCol        string
	refCol       string
	conflictCols []string
	mapKeyCol    string
	indexCol     string
	orderBy      string
	replace      bool
}

func dbColumnsOf(structType reflect.Type) ([]dbColumn, error) {
	if structType.Kind() != reflect.Struct {
		return nil, fmt.Errorf("expected struct, got %s", structType.Kind())
	}
	columns := make([]dbColumn, 0, structType.NumField())
	for fieldIdx := range structType.NumField() {
		structField := structType.Field(fieldIdx)
		tagValue := structField.Tag.Get("db")
		if tagValue == "" || tagValue == "-" {
			continue
		}
		tagParts := strings.Split(tagValue, ",")
		columnName := strings.TrimSpace(tagParts[0])
		if columnName == "" {
			continue
		}
		jsonEmpty := ""
		if len(tagParts) > 1 {
			switch strings.TrimSpace(tagParts[1]) {
			case "json":
				jsonEmpty = "{}"
			case "json_array":
				jsonEmpty = "[]"
			}
		}
		columns = append(columns, dbColumn{
			fieldIndex: fieldIdx,
			columnName: columnName,
			jsonEmpty:  jsonEmpty,
		})
	}
	return columns, nil
}

func findColumnField(columns []dbColumn, columnName string) (int, error) {
	for _, column := range columns {
		if column.columnName == columnName {
			return column.fieldIndex, nil
		}
	}
	return -1, fmt.Errorf("column %q not found in struct tags", columnName)
}

func dbRelationsOf(structType reflect.Type) ([]dbRelation, error) {
	if structType.Kind() != reflect.Struct {
		return nil, fmt.Errorf("expected struct, got %s", structType.Kind())
	}
	relations := make([]dbRelation, 0, 4)
	for fieldIdx := range structType.NumField() {
		structField := structType.Field(fieldIdx)
		tagValue := structField.Tag.Get("db_rel")
		if tagValue == "" {
			continue
		}
		rel := dbRelation{fieldIndex: fieldIdx}
		for _, rawClause := range strings.Split(tagValue, ",") {
			tagClause := strings.TrimSpace(rawClause)
			if tagClause == "" {
				continue
			}
			relAttr, relValue, hasEq := strings.Cut(tagClause, "=")
			relAttr = strings.TrimSpace(relAttr)
			relValue = strings.TrimSpace(relValue)
			switch relAttr {
			case "table":
				rel.table = relValue
			case "fk":
				rel.fkCol = relValue
			case "ref":
				rel.refCol = relValue
			case "conflict":
				if relValue != "" {
					rel.conflictCols = strings.Split(relValue, "|")
				}
			case "map_key":
				rel.mapKeyCol = relValue
			case "index":
				rel.indexCol = relValue
			case "order":
				rel.orderBy = relValue
			case "replace":
				rel.replace = !hasEq || relValue == "true" || relValue == "1"
			}
		}
		if rel.table == "" {
			return nil, fmt.Errorf("field %s db_rel tag missing table", structField.Name)
		}
		if rel.fkCol == "" || rel.refCol == "" {
			return nil, fmt.Errorf("field %s db_rel tag requires fk and ref", structField.Name)
		}
		switch structField.Type.Kind() {
		case reflect.Slice:
			rel.elemType = structField.Type.Elem()
		case reflect.Map:
			if structField.Type.Key().Kind() != reflect.String {
				return nil, fmt.Errorf("field %s db_rel map key must be string", structField.Name)
			}
			if rel.mapKeyCol == "" {
				return nil, fmt.Errorf("field %s db_rel map tag missing map_key", structField.Name)
			}
			rel.isMap = true
			rel.elemType = structField.Type.Elem()
		default:
			return nil, fmt.Errorf("field %s db_rel must be slice or map", structField.Name)
		}
		relations = append(relations, rel)
	}
	return relations, nil
}

func setIntValue(fieldVal reflect.Value, val int64) {
	if fieldVal.CanInt() {
		fieldVal.SetInt(val)
	}
}

func encodeRowValues(rowValue reflect.Value, columns []dbColumn) ([]any, error) {
	encodedValues := make([]any, 0, len(columns))
	for _, column := range columns {
		fieldValue := rowValue.Field(column.fieldIndex).Interface()
		if column.jsonEmpty == "" {
			encodedValues = append(encodedValues, fieldValue)
			continue
		}
		if rowValue.Field(column.fieldIndex).IsNil() {
			encodedValues = append(encodedValues, column.jsonEmpty)
			continue
		}
		encoded, err := json.Marshal(jsonable(fieldValue))
		if err != nil {
			return nil, err
		}
		encodedText := string(encoded)
		if encodedText == "null" {
			encodedValues = append(encodedValues, column.jsonEmpty)
		} else {
			encodedValues = append(encodedValues, encodedText)
		}
	}
	return encodedValues, nil
}

func buildUpsertSQL(tableName string, columns []dbColumn, conflictCols []string) string {
	var builder strings.Builder
	builder.WriteString("INSERT INTO ")
	builder.WriteString(tableName)
	builder.WriteString(" (")
	for colIdx, column := range columns {
		if colIdx > 0 {
			builder.WriteString(", ")
		}
		builder.WriteString(column.columnName)
	}
	builder.WriteString(") VALUES (")
	for colIdx := range columns {
		if colIdx > 0 {
			builder.WriteString(", ")
		}
		builder.WriteByte('?')
	}
	builder.WriteByte(')')
	if len(conflictCols) > 0 {
		conflictSet := make(map[string]bool, len(conflictCols))
		for _, conflictCol := range conflictCols {
			conflictSet[conflictCol] = true
		}
		builder.WriteString(" ON CONFLICT (")
		builder.WriteString(strings.Join(conflictCols, ", "))
		builder.WriteString(")")
		var updateBuilder strings.Builder
		updatedCount := 0
		for _, column := range columns {
			if conflictSet[column.columnName] {
				continue
			}
			if updatedCount > 0 {
				updateBuilder.WriteString(", ")
			}
			updateBuilder.WriteString(column.columnName)
			updateBuilder.WriteString(" = excluded.")
			updateBuilder.WriteString(column.columnName)
			updatedCount++
		}
		if updatedCount == 0 {
			builder.WriteString(" DO NOTHING")
		} else {
			builder.WriteString(" DO UPDATE SET ")
			builder.WriteString(updateBuilder.String())
		}
	}
	return builder.String()
}

func saveObject(ctx context.Context, target saveTarget, obj any) error {
	mu.Lock()
	defer mu.Unlock()
	txn, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := writeObjectTx(ctx, txn, target, obj); err != nil {
		_ = txn.Rollback()
		return err
	}
	return txn.Commit()
}

func writeObjectTx(ctx context.Context, txn *Tx, target saveTarget, obj any) error {
	for _, statement := range target.preStatements {
		if _, err := txn.ExecContext(ctx, statement.sql, statement.args...); err != nil {
			return err
		}
	}
	if obj == nil {
		return errors.New("saveObject received nil object")
	}
	rowsVal := reflect.ValueOf(obj)
	for rowsVal.Kind() == reflect.Pointer {
		if rowsVal.IsNil() {
			return errors.New("saveObject received nil pointer")
		}
		rowsVal = rowsVal.Elem()
	}
	var sliceVal reflect.Value
	if rowsVal.Kind() == reflect.Slice {
		sliceVal = rowsVal
	} else {
		sliceVal = reflect.MakeSlice(reflect.SliceOf(rowsVal.Type()), 1, 1)
		sliceVal.Index(0).Set(rowsVal)
	}
	if sliceVal.Len() == 0 {
		return nil
	}
	elemType := sliceVal.Type().Elem()
	columns, err := dbColumnsOf(elemType)
	if err != nil {
		return err
	}
	relations, err := dbRelationsOf(elemType)
	if err != nil {
		return err
	}
	upsertSQL := buildUpsertSQL(target.table, columns, target.conflictCols)
	for rowIdx := range sliceVal.Len() {
		rowVal := sliceVal.Index(rowIdx)
		rowArgs, err := encodeRowValues(rowVal, columns)
		if err != nil {
			return err
		}
		if _, err := txn.ExecContext(ctx, upsertSQL, rowArgs...); err != nil {
			return err
		}
		for _, rel := range relations {
			if err := writeRelationTx(ctx, txn, rowVal, columns, rel); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeRelationTx(ctx context.Context, txn *Tx, parentRow reflect.Value, parentCols []dbColumn, rel dbRelation) error {
	refFieldIdx, err := findColumnField(parentCols, rel.refCol)
	if err != nil {
		return err
	}
	refVal := parentRow.Field(refFieldIdx)
	childCols, err := dbColumnsOf(rel.elemType)
	if err != nil {
		return err
	}
	fkFieldIdx, err := findColumnField(childCols, rel.fkCol)
	if err != nil {
		return err
	}
	indexFieldIdx := -1
	if rel.indexCol != "" {
		indexFieldIdx, err = findColumnField(childCols, rel.indexCol)
		if err != nil {
			return err
		}
	}
	mapKeyFieldIdx := -1
	if rel.isMap {
		mapKeyFieldIdx, err = findColumnField(childCols, rel.mapKeyCol)
		if err != nil {
			return err
		}
	}

	relVal := parentRow.Field(rel.fieldIndex)
	rowCount := relVal.Len()
	childRows := reflect.MakeSlice(reflect.SliceOf(rel.elemType), rowCount, rowCount)
	var keys []string
	if rel.isMap {
		keys = make([]string, 0, rowCount)
		for _, keyVal := range relVal.MapKeys() {
			keys = append(keys, keyVal.String())
		}
		sort.Strings(keys)
	}
	for idx := range rowCount {
		elemCopy := reflect.New(rel.elemType).Elem()
		if rel.isMap {
			keyText := keys[idx]
			elemCopy.Set(relVal.MapIndex(reflect.ValueOf(keyText)))
			elemCopy.Field(mapKeyFieldIdx).SetString(keyText)
		} else {
			elemCopy.Set(relVal.Index(idx))
		}
		fkField := elemCopy.Field(fkFieldIdx)
		if !refVal.Type().AssignableTo(fkField.Type()) {
			return fmt.Errorf("relation %s fk %s type %s incompatible with ref %s", rel.table, rel.fkCol, fkField.Type(), refVal.Type())
		}
		fkField.Set(refVal)
		if indexFieldIdx >= 0 {
			setIntValue(elemCopy.Field(indexFieldIdx), int64(idx))
		}
		childRows.Index(idx).Set(elemCopy)
	}

	var preStatements []sqlStatement
	if rel.replace && rel.fkCol != "" {
		var delBuilder strings.Builder
		delBuilder.WriteString("DELETE FROM ")
		delBuilder.WriteString(rel.table)
		delBuilder.WriteString(" WHERE ")
		delBuilder.WriteString(rel.fkCol)
		delBuilder.WriteString(" = ?")
		preStatements = []sqlStatement{{sql: delBuilder.String(), args: []any{refVal.Interface()}}}
	}
	return writeObjectTx(ctx, txn, saveTarget{
		table:         rel.table,
		conflictCols:  rel.conflictCols,
		preStatements: preStatements,
	}, childRows.Interface())
}

func loadObjects(ctx context.Context, tableName, whereClause string, args []any, orderBy string, dest any) error {
	destPtr := reflect.ValueOf(dest)
	if destPtr.Kind() != reflect.Pointer || destPtr.IsNil() {
		return errors.New("loadObjects destination must be a non-nil pointer")
	}
	mu.Lock()
	defer mu.Unlock()
	return loadObjectsLocked(ctx, tableName, whereClause, args, orderBy, destPtr.Elem())
}

func queryTableRows(ctx context.Context, tableName, whereClause string, args []any, orderBy string, elemType reflect.Type, columns []dbColumn, limitOne bool) (reflect.Value, error) {
	var builder strings.Builder
	builder.WriteString("SELECT ")
	for colIdx, column := range columns {
		if colIdx > 0 {
			builder.WriteString(", ")
		}
		builder.WriteString(column.columnName)
	}
	builder.WriteString(" FROM ")
	builder.WriteString(tableName)
	if whereClause != "" {
		builder.WriteString(" WHERE ")
		builder.WriteString(whereClause)
	}
	if orderBy != "" {
		builder.WriteString(" ORDER BY ")
		builder.WriteString(orderBy)
	}
	if limitOne {
		builder.WriteString(" LIMIT 1")
	}

	queried, err := db.QueryContext(ctx, builder.String(), args...)
	if err != nil {
		return reflect.Value{}, err
	}
	defer func() { _ = queried.Close() }()

	loadedRows := reflect.MakeSlice(reflect.SliceOf(elemType), 0, 4)
	for queried.Next() {
		elemPtr := reflect.New(elemType)
		elemStruct := elemPtr.Elem()
		jsonTexts := make([]string, len(columns))
		scanTargets := make([]any, len(columns))
		for colIdx, column := range columns {
			if column.jsonEmpty != "" {
				scanTargets[colIdx] = &jsonTexts[colIdx]
			} else {
				scanTargets[colIdx] = elemStruct.Field(column.fieldIndex).Addr().Interface()
			}
		}
		if err := queried.Scan(scanTargets...); err != nil {
			return reflect.Value{}, err
		}
		for colIdx, column := range columns {
			if column.jsonEmpty == "" {
				continue
			}
			trimmed := strings.TrimSpace(jsonTexts[colIdx])
			if trimmed == "" {
				continue
			}
			if err := json.Unmarshal([]byte(trimmed), elemStruct.Field(column.fieldIndex).Addr().Interface()); err != nil {
				return reflect.Value{}, err
			}
		}
		loadedRows = reflect.Append(loadedRows, elemStruct)
		if limitOne {
			break
		}
	}
	if err := queried.Err(); err != nil {
		return reflect.Value{}, err
	}
	return loadedRows, nil
}

func loadObjectsLocked(ctx context.Context, tableName, whereClause string, args []any, orderBy string, destVal reflect.Value) error {
	isSlice := destVal.Kind() == reflect.Slice
	elemType := destVal.Type()
	if isSlice {
		elemType = elemType.Elem()
	}
	columns, err := dbColumnsOf(elemType)
	if err != nil {
		return err
	}
	relations, err := dbRelationsOf(elemType)
	if err != nil {
		return err
	}
	loadedRows, err := queryTableRows(ctx, tableName, whereClause, args, orderBy, elemType, columns, !isSlice)
	if err != nil {
		return err
	}
	for rowIdx := range loadedRows.Len() {
		if err := loadRowRelationsLocked(ctx, loadedRows.Index(rowIdx), columns, relations); err != nil {
			return err
		}
	}
	if !isSlice {
		if loadedRows.Len() == 0 {
			return sql.ErrNoRows
		}
		destVal.Set(loadedRows.Index(0))
		return nil
	}
	destVal.Set(loadedRows)
	return nil
}

func loadRowRelationsLocked(ctx context.Context, rowVal reflect.Value, parentCols []dbColumn, relations []dbRelation) error {
	for _, rel := range relations {
		refFieldIdx, err := findColumnField(parentCols, rel.refCol)
		if err != nil {
			return err
		}
		refVal := rowVal.Field(refFieldIdx).Interface()
		childSlicePtr := reflect.New(reflect.SliceOf(rel.elemType))
		var whereBuilder strings.Builder
		whereBuilder.WriteString(rel.fkCol)
		whereBuilder.WriteString(" = ?")
		if err := loadObjectsLocked(ctx, rel.table, whereBuilder.String(), []any{refVal}, rel.orderBy, childSlicePtr.Elem()); err != nil {
			return err
		}
		childSlice := childSlicePtr.Elem()
		if !rel.isMap {
			rowVal.Field(rel.fieldIndex).Set(childSlice)
			continue
		}
		if childSlice.Len() == 0 {
			continue
		}
		childCols, err := dbColumnsOf(rel.elemType)
		if err != nil {
			return err
		}
		mapKeyFieldIdx, err := findColumnField(childCols, rel.mapKeyCol)
		if err != nil {
			return err
		}
		relMap := reflect.MakeMapWithSize(rowVal.Field(rel.fieldIndex).Type(), childSlice.Len())
		for childIdx := range childSlice.Len() {
			childElem := childSlice.Index(childIdx)
			relMap.SetMapIndex(childElem.Field(mapKeyFieldIdx), childElem)
		}
		rowVal.Field(rel.fieldIndex).Set(relMap)
	}
	return nil
}
