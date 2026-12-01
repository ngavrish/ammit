package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const evidenceMaxBytes = 512 << 20

const evidenceFieldMax = 1 << 20

var evidenceKinds = map[string]bool{"video": true, "screenshot": true, "log": true}

var evidenceStatuses = map[string]bool{"passed": true, "failed": true, "skipped": true}

var evidenceFields = []string{"ticket", "run", "test", "classname", "feature",
	"status", "kind", "meta", "file"}

var evidenceMimes = map[string]string{
	".webm": "video/webm",
	".mp4":  "video/mp4",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".txt":  "text/plain; charset=utf-8",
	".log":  "text/plain; charset=utf-8",
}

var evidenceTicket = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

func evidenceExt(filename string) (ext, mime string) {
	ext = strings.ToLower(path.Ext(filename))
	if mimeType, ok := evidenceMimes[ext]; ok {
		return ext, mimeType
	}
	return "", "application/octet-stream"
}

func evidenceKey(ticket, sum, ext string) string {
	return ticket + "/" + sum + ext
}

type evidenceStore interface {
	stat(ctx context.Context, key string) (version string, found bool, err error)
	put(ctx context.Context, key string, body io.Reader, size int64, mime string) (version string, err error)

	open(ctx context.Context, key, version string) (io.ReadSeekCloser, int64, error)
}

var evidence evidenceStore

var evidenceLocks sync.Map

type minioStore struct {
	client *minio.Client
	bucket string
}

func (m minioStore) stat(ctx context.Context, key string) (string, bool, error) {
	stat, err := m.client.StatObject(ctx, m.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		if code := minio.ToErrorResponse(err).Code; code == minio.NoSuchKey || code == "NotFound" {
			return "", false, nil
		}
		return "", false, err
	}
	return stat.VersionID, true, nil
}

func (m minioStore) put(ctx context.Context, key string, body io.Reader, size int64, mime string) (string, error) {
	upload, err := m.client.PutObject(ctx, m.bucket, key, body, size,
		minio.PutObjectOptions{ContentType: mime})
	if err != nil {
		return "", err
	}
	return upload.VersionID, nil
}

func (m minioStore) open(ctx context.Context, key, version string) (io.ReadSeekCloser, int64, error) {
	object, err := m.client.GetObject(ctx, m.bucket, key, minio.GetObjectOptions{VersionID: version})
	if err != nil {
		return nil, 0, err
	}

	stat, err := object.Stat()
	if err != nil {
		_ = object.Close()
		return nil, 0, err
	}
	return object, stat.Size, nil
}

func openEvidenceStore() (evidenceStore, string) {
	endpoint := os.Getenv("AMMIT_EVIDENCE_S3_ENDPOINT")
	bucket := os.Getenv("AMMIT_EVIDENCE_S3_BUCKET")
	user := os.Getenv("AMMIT_EVIDENCE_S3_USER")
	password := os.Getenv("AMMIT_EVIDENCE_S3_PASSWORD")
	if endpoint == "" && bucket == "" && user == "" && password == "" {
		return nil, "AMMIT_EVIDENCE_S3_* are not set"
	}
	var missing []string
	for envName, envValue := range map[string]string{
		"AMMIT_EVIDENCE_S3_ENDPOINT": endpoint, "AMMIT_EVIDENCE_S3_BUCKET": bucket,
		"AMMIT_EVIDENCE_S3_USER": user, "AMMIT_EVIDENCE_S3_PASSWORD": password,
	} {
		if envValue == "" {
			missing = append(missing, envName)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, "not set: " + strings.Join(missing, ", ")
	}

	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" {
		return nil, fmt.Sprintf("AMMIT_EVIDENCE_S3_ENDPOINT is not a URL: %q", endpoint)
	}
	client, err := minio.New(parsed.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(user, password, ""),
		Secure: parsed.Scheme == "https",

		Region:       env("AMMIT_EVIDENCE_S3_REGION", "us-east-1"),
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return nil, err.Error()
	}
	return minioStore{client: client, bucket: bucket}, ""
}

var evidenceUnconfigured = "AMMIT_EVIDENCE_S3_* are not set"

var errTooLarge = errors.New("too large")

func spoolEvidence(part io.Reader) (*os.File, string, int64, error) {
	spool, err := os.CreateTemp("", "ammit-evidence-*")
	if err != nil {
		return nil, "", 0, err
	}
	hash := sha256.New()
	written, err := io.CopyN(io.MultiWriter(spool, hash), part, evidenceMaxBytes+1)
	if err != nil && !errors.Is(err, io.EOF) {
		dropTemp(spool)
		return nil, "", 0, err
	}
	if written > evidenceMaxBytes {
		dropTemp(spool)
		return nil, "", 0, errTooLarge
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		dropTemp(spool)
		return nil, "", 0, err
	}
	return spool, hex.EncodeToString(hash.Sum(nil)), written, nil
}

func dropTemp(f *os.File) {
	_ = f.Close()
	_ = os.Remove(f.Name())
}

func postEvidence(db *DB, mu *sync.Mutex, store evidenceStore, w http.ResponseWriter, r *http.Request) {
	if store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "the evidence store is not configured: " + evidenceUnconfigured})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, evidenceMaxBytes+4*evidenceFieldMax)
	reader, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not multipart/form-data: " + err.Error()})
		return
	}
	fields := map[string]string{}
	var dropped []string
	var spool *os.File
	var sum, filename string
	var size int64
	defer func() {
		if spool != nil {
			dropTemp(spool)
		}
	}()
	tooLarge := func() {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"error": fmt.Sprintf("over %d MiB", evidenceMaxBytes>>20)})
	}
	for {
		formPart, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var big *http.MaxBytesError
			if errors.As(err, &big) {
				tooLarge()
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad multipart body: " + err.Error()})
			return
		}
		field := formPart.FormName()
		switch {
		case field == "file":
			if spool != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "one file per upload"})
				return
			}
			filename = formPart.FileName()
			spool, sum, size, err = spoolEvidence(formPart)
			if err != nil {
				var big *http.MaxBytesError
				if errors.Is(err, errTooLarge) || errors.As(err, &big) {
					tooLarge()
					return
				}
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file: " + err.Error()})
				return
			}
		case isEvidenceField(field):
			fieldText, err := readField(formPart)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": field + ": " + err.Error()})
				return
			}
			fields[field] = strings.TrimSpace(fieldText)
		default:
			dropped = append(dropped, field)
		}
		_ = formPart.Close()
	}
	sort.Strings(dropped)

	evidence, problem := evidenceRowOf(fields, spool != nil)
	if problem != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": problem})
		return
	}
	ext, mime := evidenceExt(filename)
	objectKey := evidenceKey(evidence.ticket, sum, ext)

	version, err := storeEvidence(r.Context(), store, objectKey, spool, size, mime)
	if err != nil {

		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "evidence store: " + err.Error()})
		return
	}

	receivedAt := float64(time.Now().UnixNano()) / 1e9
	mu.Lock()

	_, err = db.ExecContext(r.Context(), `
		INSERT INTO evidence (at, ticket, run, test, classname, feature, status, kind,
		                      sha256, bytes, mime, key, version_id, meta)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (run, test, kind, sha256) DO UPDATE SET
		  at=excluded.at, ticket=excluded.ticket, classname=excluded.classname,
		  feature=excluded.feature, status=excluded.status, bytes=excluded.bytes,
		  mime=excluded.mime, key=excluded.key, version_id=excluded.version_id,
		  meta=excluded.meta`,
		receivedAt, evidence.ticket, evidence.run, evidence.test, evidence.classname, evidence.feature, evidence.status,
		evidence.kind, sum, size, mime, objectKey, version, evidence.meta)
	mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	reply := map[string]any{"sha256": sum, "key": objectKey, "version_id": version, "bytes": size}
	if len(dropped) > 0 {
		reply["dropped"] = dropped
	}
	writeJSON(w, http.StatusCreated, reply)
}

func storeEvidence(ctx context.Context, store evidenceStore, key string, body io.Reader, size int64, mime string) (string, error) {
	lock, _ := evidenceLocks.LoadOrStore(key, &sync.Mutex{})
	keyMu, _ := lock.(*sync.Mutex)
	keyMu.Lock()
	defer keyMu.Unlock()

	version, exists, err := store.stat(ctx, key)
	if err != nil {
		return "", err
	}
	if exists {
		return version, nil
	}
	return store.put(ctx, key, body, size, mime)
}

func isEvidenceField(name string) bool {
	for _, field := range evidenceFields {
		if field == name && field != "file" {
			return true
		}
	}
	return false
}

func readField(part *multipart.Part) (string, error) {
	fieldBytes, err := io.ReadAll(io.LimitReader(part, evidenceFieldMax+1))
	if err != nil {
		return "", err
	}
	if len(fieldBytes) > evidenceFieldMax {
		return "", fmt.Errorf("over %d bytes", evidenceFieldMax)
	}
	return string(fieldBytes), nil
}

type evidenceRow struct {
	ticket, run, test, classname, feature, status, kind, meta string
}

func evidenceRowOf(f map[string]string, hasFile bool) (evidenceRow, string) {
	evidence := evidenceRow{
		ticket: f["ticket"], run: f["run"], test: f["test"],
		classname: f["classname"], feature: f["feature"],
		status: strings.ToLower(f["status"]), kind: strings.ToLower(f["kind"]),
		meta: f["meta"],
	}
	var missing []string
	for _, need := range []struct{ name, value string }{
		{"ticket", evidence.ticket}, {"run", evidence.run}, {"test", evidence.test}, {"kind", evidence.kind},
	} {
		if need.value == "" {
			missing = append(missing, need.name)
		}
	}
	if !hasFile {
		missing = append(missing, "file")
	}
	if len(missing) > 0 {
		return evidence, "missing: " + strings.Join(missing, ", ")
	}
	if !evidenceKinds[evidence.kind] {
		return evidence, fmt.Sprintf("kind %q is not one of video, screenshot, log", evidence.kind)
	}
	if evidence.status != "" && !evidenceStatuses[evidence.status] {
		return evidence, fmt.Sprintf("status %q is not one of passed, failed, skipped", evidence.status)
	}
	if !evidenceTicket.MatchString(evidence.ticket) {
		return evidence, fmt.Sprintf("ticket %q is not a tracker key", evidence.ticket)
	}
	if evidence.meta != "" && !json.Valid([]byte(evidence.meta)) {
		return evidence, "meta is not JSON"
	}
	return evidence, ""
}

func getEvidence(db *DB, mu *sync.Mutex, w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	ticket, run, test := strings.TrimSpace(query.Get("ticket")),
		strings.TrimSpace(query.Get("run")), query.Get("test")
	const cols = `SELECT at, ticket, run, test, classname, feature, status, kind,
	                     sha256, bytes, mime FROM evidence `
	const order = ` ORDER BY test, kind, at`
	var (
		rows *sql.Rows
		err  error
	)
	ctx := r.Context()
	mu.Lock()
	switch {
	case run != "" && test != "":
		rows, err = db.QueryContext(ctx, cols+`WHERE run = ? AND test = ?`+order, run, test)
	case run != "":
		rows, err = db.QueryContext(ctx, cols+`WHERE run = ?`+order, run)
	case ticket != "" && test != "":
		rows, err = db.QueryContext(ctx, cols+`WHERE ticket = ? AND test = ?`+order, ticket, test)
	case ticket != "":
		rows, err = db.QueryContext(ctx, cols+`WHERE ticket = ?`+order, ticket)
	default:
		mu.Unlock()

		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ticket or run is required"})
		return
	}
	mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer func() { _ = rows.Close() }()
	records := []map[string]any{}
	for rows.Next() {
		var at float64
		var bytes int64
		var tk, rn, ts, cls, feat, status, kind, sum, mime sql.NullString
		if err := rows.Scan(&at, &tk, &rn, &ts, &cls, &feat, &status, &kind,
			&sum, &bytes, &mime); err != nil {
			continue
		}
		records = append(records, map[string]any{
			"at": at, "ticket": tk.String, "run": rn.String, "test": ts.String,
			"classname": cls.String, "feature": feat.String, "status": status.String,
			"kind": kind.String, "sha256": sum.String, "bytes": bytes, "mime": mime.String,
			"url": "/evidence/file/" + sum.String,
		})
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": records})
}

func serveEvidenceFile(db *DB, mu *sync.Mutex, store evidenceStore, w http.ResponseWriter, r *http.Request) {
	sum := r.PathValue("sha256")
	if !sha256Hex.MatchString(sum) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a sha256 (64 lowercase hex)"})
		return
	}
	var key, mime, version string
	mu.Lock()

	err := db.QueryRowContext(r.Context(), `SELECT key, mime, coalesce(version_id, '')
		FROM evidence WHERE sha256 = ? ORDER BY id LIMIT 1`, sum).Scan(&key, &mime, &version)
	mu.Unlock()
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such evidence"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "the evidence store is not configured: " + evidenceUnconfigured})
		return
	}

	object, _, err := store.open(r.Context(), key, version)
	if err != nil {
		log.Printf("ammit: evidence %s: %v", key, err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "evidence store: " + err.Error()})
		return
	}
	defer func() { _ = object.Close() }()
	w.Header().Set("Content-Type", mime)

	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", `"`+sum+`"`)
	http.ServeContent(w, r, "", time.Time{}, object)
}
