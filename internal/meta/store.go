// Package meta keeps the S3 namespace (buckets, objects, multipart uploads) and
// the blob reference counts in SQLite. Object bytes live in a blob backend.
package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound     = errors.New("not found")
	ErrNoSuchBucket = errors.New("no such bucket")
	ErrExists       = errors.New("already exists")
	ErrNotEmpty     = errors.New("bucket not empty")
	ErrInvalidPart  = errors.New("invalid part")
)

type Bucket struct {
	Name      string
	CreatedAt time.Time
}

// Blob is one stored chunk of object data in the backend.
type Blob struct {
	ID   int64
	Ref  string
	Size int64
}

type Object struct {
	Bucket     string
	Key        string
	Size       int64
	ETag       string
	Headers    map[string]string // Content-Type, Cache-Control, x-amz-meta-*, checksums ...
	Tags       map[string]string
	ModifiedAt time.Time
	Blobs      []Blob
}

type Upload struct {
	ID        string
	Bucket    string
	Key       string
	Headers   map[string]string
	CreatedAt time.Time
}

type Part struct {
	Number     int
	Size       int64
	ETag       string
	ModifiedAt time.Time
	BlobIDs    []int64
}

type Store struct {
	db      *sql.DB
	changes atomic.Int64
}

const schema = `
CREATE TABLE IF NOT EXISTS settings (k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS buckets (name TEXT PRIMARY KEY, created_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS blobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	ref TEXT NOT NULL,
	size INTEGER NOT NULL,
	refcount INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS blobs_garbage ON blobs(refcount) WHERE refcount <= 0;
CREATE TABLE IF NOT EXISTS objects (
	bucket TEXT NOT NULL,
	key TEXT NOT NULL,
	size INTEGER NOT NULL,
	etag TEXT NOT NULL,
	headers TEXT NOT NULL,
	tags TEXT NOT NULL,
	modified_at INTEGER NOT NULL,
	blobs TEXT NOT NULL,
	PRIMARY KEY (bucket, key)
);
CREATE TABLE IF NOT EXISTS uploads (
	id TEXT PRIMARY KEY,
	bucket TEXT NOT NULL,
	key TEXT NOT NULL,
	headers TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS uploads_by_key ON uploads(bucket, key, id);
CREATE TABLE IF NOT EXISTS replicas (
	primary_msg INTEGER NOT NULL,
	account TEXT NOT NULL,
	msg_id INTEGER NOT NULL,
	PRIMARY KEY (primary_msg, account)
);
CREATE TABLE IF NOT EXISTS bucket_policies (bucket TEXT PRIMARY KEY, policy TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS parts (
	upload_id TEXT NOT NULL,
	number INTEGER NOT NULL,
	size INTEGER NOT NULL,
	etag TEXT NOT NULL,
	modified_at INTEGER NOT NULL,
	blobs TEXT NOT NULL,
	PRIMARY KEY (upload_id, number)
);
`

func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One writer avoids SQLITE_BUSY between concurrent transactions.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Changes is a counter that grows with every write, used to decide when a
// metadata backup is due.
func (s *Store) Changes() int64 { return s.changes.Load() }

// Snapshot writes a consistent copy of the database to path.
func (s *Store) Snapshot(ctx context.Context, path string) error {
	_, err := s.db.ExecContext(ctx, "VACUUM INTO ?", path)
	return err
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.changes.Add(1)
	return nil
}

// --- settings ---

func (s *Store) Setting(ctx context.Context, k string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, "SELECT v FROM settings WHERE k = ?", k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return v, err
}

func (s *Store) SetSetting(ctx context.Context, k, v string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO settings(k, v) VALUES(?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v", k, v)
		return err
	})
}

func (s *Store) DeleteSetting(ctx context.Context, k string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM settings WHERE k = ?", k)
		return err
	})
}

// --- buckets ---

func (s *Store) CreateBucket(ctx context.Context, name string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec("INSERT INTO buckets(name, created_at) VALUES(?, ?) ON CONFLICT DO NOTHING", name, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrExists
		}
		return nil
	})
}

func (s *Store) DeleteBucket(ctx context.Context, name string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := bucketExists(tx, name); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow("SELECT (SELECT COUNT(*) FROM objects WHERE bucket = ?) + (SELECT COUNT(*) FROM uploads WHERE bucket = ?)", name, name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrNotEmpty
		}
		if _, err := tx.Exec("DELETE FROM bucket_policies WHERE bucket = ?", name); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM buckets WHERE name = ?", name)
		return err
	})
}

// BucketPolicy is the bucket's access policy document.
func (s *Store) BucketPolicy(ctx context.Context, bucket string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, "SELECT policy FROM bucket_policies WHERE bucket = ?", bucket).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return v, err
}

func (s *Store) SetBucketPolicy(ctx context.Context, bucket, policy string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := bucketExists(tx, bucket); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO bucket_policies(bucket, policy) VALUES(?, ?) ON CONFLICT(bucket) DO UPDATE SET policy = excluded.policy", bucket, policy)
		return err
	})
}

func (s *Store) DeleteBucketPolicy(ctx context.Context, bucket string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM bucket_policies WHERE bucket = ?", bucket)
		return err
	})
}

// BucketPolicies maps every bucket that has a policy to it.
func (s *Store) BucketPolicies(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT bucket, policy FROM bucket_policies")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var b, p string
		if err := rows.Scan(&b, &p); err != nil {
			return nil, err
		}
		out[b] = p
	}
	return out, rows.Err()
}

func (s *Store) GetBucket(ctx context.Context, name string) (Bucket, error) {
	var ms int64
	err := s.db.QueryRowContext(ctx, "SELECT created_at FROM buckets WHERE name = ?", name).Scan(&ms)
	if errors.Is(err, sql.ErrNoRows) {
		return Bucket{}, ErrNoSuchBucket
	}
	return Bucket{Name: name, CreatedAt: time.UnixMilli(ms)}, err
}

func (s *Store) ListBuckets(ctx context.Context) ([]Bucket, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT name, created_at FROM buckets ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bucket
	for rows.Next() {
		var b Bucket
		var ms int64
		if err := rows.Scan(&b.Name, &ms); err != nil {
			return nil, err
		}
		b.CreatedAt = time.UnixMilli(ms)
		out = append(out, b)
	}
	return out, rows.Err()
}

func bucketExists(tx *sql.Tx, name string) error {
	var one int
	err := tx.QueryRow("SELECT 1 FROM buckets WHERE name = ?", name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoSuchBucket
	}
	return err
}

// --- blobs ---

// AddBlob records a freshly stored blob. It starts with one reference owned by
// the caller, which passes it on to an object or part, or drops it with
// ReleaseBlobs on failure.
func (s *Store) AddBlob(ctx context.Context, ref string, size int64) (Blob, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec("INSERT INTO blobs(ref, size, refcount) VALUES(?, ?, 1)", ref, size)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return Blob{ID: id, Ref: ref, Size: size}, err
}

func (s *Store) ReleaseBlobs(ctx context.Context, blobs []Blob) error {
	ids := make([]int64, len(blobs))
	for i, b := range blobs {
		ids[i] = b.ID
	}
	return s.tx(ctx, func(tx *sql.Tx) error { return addRefs(tx, ids, -1) })
}

// RetainBlobs adds a reference to blobs that are still live, so a copy can
// share them. It reports false, changing nothing, if any is already garbage.
func (s *Store) RetainBlobs(ctx context.Context, blobs []Blob) (bool, error) {
	ok := true
	err := s.tx(ctx, func(tx *sql.Tx) error {
		ids := make([]int64, len(blobs))
		for i, b := range blobs {
			var n int
			if err := tx.QueryRow("SELECT refcount FROM blobs WHERE id = ?", b.ID).Scan(&n); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					ok = false
					return nil
				}
				return err
			}
			if n <= 0 {
				ok = false
				return nil
			}
			ids[i] = b.ID
		}
		return addRefs(tx, ids, 1)
	})
	return ok && err == nil, err
}

func addRefs(tx *sql.Tx, ids []int64, delta int) error {
	for _, id := range ids {
		if _, err := tx.Exec("UPDATE blobs SET refcount = refcount + ? WHERE id = ?", delta, id); err != nil {
			return err
		}
	}
	return nil
}

// LiveBlobs lists blobs something still refers to, in id order after the
// given id, for jobs that walk every blob a page at a time.
func (s *Store) LiveBlobs(ctx context.Context, after int64, limit int) ([]Blob, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, ref, size FROM blobs WHERE id > ? AND refcount > 0 ORDER BY id LIMIT ?", after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Blob
	for rows.Next() {
		var b Blob
		if err := rows.Scan(&b.ID, &b.Ref, &b.Size); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ReplaceBlobRef swaps a blob's ref if it is still old and the blob still
// live. It reports false, changing nothing, otherwise: the caller then
// undoes whatever the new ref added, since garbage collection may already
// have read the old one.
func (s *Store) ReplaceBlobRef(ctx context.Context, id int64, old, new string) (bool, error) {
	res, err := s.db.ExecContext(ctx, "UPDATE blobs SET ref = ? WHERE id = ? AND ref = ? AND refcount > 0", new, id, old)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// BlobCopies counts live blobs by how many copies their ref records: the
// first one plus those under "c" (MEGA refs).
func (s *Store) BlobCopies(ctx context.Context) (map[int]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT 1 + COALESCE(json_array_length(CASE WHEN json_valid(ref) THEN ref ELSE '{}' END, '$.c'), 0), COUNT(*)
		FROM blobs WHERE refcount > 0 GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]int{}
	for rows.Next() {
		var copies, n int
		if err := rows.Scan(&copies, &n); err != nil {
			return nil, err
		}
		out[copies] = n
	}
	return out, rows.Err()
}

// GarbageBlobs returns blobs no object or part refers to any more.
func (s *Store) GarbageBlobs(ctx context.Context, limit int) ([]Blob, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, ref, size FROM blobs WHERE refcount <= 0 LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Blob
	for rows.Next() {
		var b Blob
		if err := rows.Scan(&b.ID, &b.Ref, &b.Size); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) ForgetBlobs(ctx context.Context, blobs []Blob) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, b := range blobs {
			if _, err := tx.Exec("DELETE FROM blobs WHERE id = ? AND refcount <= 0", b.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

func blobsByID(tx *sql.Tx, ids []int64) ([]Blob, error) {
	out := make([]Blob, 0, len(ids))
	for _, id := range ids {
		b := Blob{ID: id}
		if err := tx.QueryRow("SELECT ref, size FROM blobs WHERE id = ?", id).Scan(&b.Ref, &b.Size); err != nil {
			return nil, fmt.Errorf("blob %d: %w", id, err)
		}
		out = append(out, b)
	}
	return out, nil
}

// --- objects ---

// PutObject stores obj, taking over the caller's reference on obj.Blobs and
// releasing the blobs of the object it replaces.
func (s *Store) PutObject(ctx context.Context, obj Object) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := bucketExists(tx, obj.Bucket); err != nil {
			return err
		}
		return putObject(tx, obj)
	})
}

func putObject(tx *sql.Tx, obj Object) error {
	if err := releaseObject(tx, obj.Bucket, obj.Key); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	ids := make([]int64, len(obj.Blobs))
	for i, b := range obj.Blobs {
		ids[i] = b.ID
	}
	_, err := tx.Exec(`INSERT INTO objects(bucket, key, size, etag, headers, tags, modified_at, blobs) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		obj.Bucket, obj.Key, obj.Size, obj.ETag, mustJSON(obj.Headers), mustJSON(obj.Tags), obj.ModifiedAt.UnixMilli(), mustJSON(ids))
	return err
}

func releaseObject(tx *sql.Tx, bucket, key string) error {
	var raw string
	err := tx.QueryRow("SELECT blobs FROM objects WHERE bucket = ? AND key = ?", bucket, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var ids []int64
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return err
	}
	if err := addRefs(tx, ids, -1); err != nil {
		return err
	}
	_, err = tx.Exec("DELETE FROM objects WHERE bucket = ? AND key = ?", bucket, key)
	return err
}

// CopyObject points dst at the blobs of src without copying any bytes.
// mutate adjusts the copy (metadata replacement) before it is stored.
func (s *Store) CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, mutate func(*Object) error) (Object, error) {
	var out Object
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := bucketExists(tx, dstBucket); err != nil {
			return err
		}
		src, err := getObject(tx, srcBucket, srcKey)
		if err != nil {
			return err
		}
		ids := make([]int64, len(src.Blobs))
		for i, b := range src.Blobs {
			ids[i] = b.ID
		}
		// Add the copy's references before the old destination (maybe src itself) lets go.
		if err := addRefs(tx, ids, 1); err != nil {
			return err
		}
		dst := src
		dst.Bucket, dst.Key = dstBucket, dstKey
		dst.ModifiedAt = time.Now()
		if err := mutate(&dst); err != nil {
			return err
		}
		if err := putObject(tx, dst); err != nil {
			return err
		}
		out = dst
		return nil
	})
	return out, err
}

func (s *Store) GetObject(ctx context.Context, bucket, key string) (Object, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Object{}, err
	}
	defer tx.Rollback()
	if err := bucketExists(tx, bucket); err != nil {
		return Object{}, err
	}
	return getObject(tx, bucket, key)
}

func getObject(tx *sql.Tx, bucket, key string) (Object, error) {
	obj := Object{Bucket: bucket, Key: key}
	var headers, tags, blobs string
	var ms int64
	err := tx.QueryRow("SELECT size, etag, headers, tags, modified_at, blobs FROM objects WHERE bucket = ? AND key = ?", bucket, key).
		Scan(&obj.Size, &obj.ETag, &headers, &tags, &ms, &blobs)
	if errors.Is(err, sql.ErrNoRows) {
		return obj, ErrNotFound
	}
	if err != nil {
		return obj, err
	}
	obj.ModifiedAt = time.UnixMilli(ms)
	var ids []int64
	if err := unmarshalAll(headers, &obj.Headers, tags, &obj.Tags, blobs, &ids); err != nil {
		return obj, err
	}
	obj.Blobs, err = blobsByID(tx, ids)
	return obj, err
}

func (s *Store) DeleteObject(ctx context.Context, bucket, key string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := bucketExists(tx, bucket); err != nil {
			return err
		}
		err := releaseObject(tx, bucket, key)
		if errors.Is(err, ErrNotFound) {
			return nil // S3 deletes are idempotent
		}
		return err
	})
}

func (s *Store) SetTags(ctx context.Context, bucket, key string, tags map[string]string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec("UPDATE objects SET tags = ? WHERE bucket = ? AND key = ?", mustJSON(tags), bucket, key)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// ObjectInfo is a listing row; it carries no blob list.
type ObjectInfo struct {
	Key        string
	Size       int64
	ETag       string
	ModifiedAt time.Time
}

// ListObjects returns up to limit objects whose key starts with prefix and
// comes after start (or at it, when inclusive), in key byte order.
func (s *Store) ListObjects(ctx context.Context, bucket, prefix, start string, inclusive bool, limit int) ([]ObjectInfo, error) {
	op := ">"
	if inclusive {
		op = ">="
	}
	q := "SELECT key, size, etag, modified_at FROM objects WHERE bucket = ? AND key " + op + " ?"
	args := []any{bucket, start}
	if prefix != "" {
		q += " AND key >= ?"
		args = append(args, prefix)
		if upper, ok := PrefixEnd(prefix); ok {
			q += " AND key < ?"
			args = append(args, upper)
		}
	}
	q += " ORDER BY key LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ObjectInfo
	for rows.Next() {
		var o ObjectInfo
		var ms int64
		if err := rows.Scan(&o.Key, &o.Size, &o.ETag, &ms); err != nil {
			return nil, err
		}
		o.ModifiedAt = time.UnixMilli(ms)
		out = append(out, o)
	}
	return out, rows.Err()
}

// PrefixEnd returns the smallest string greater than every string starting
// with prefix, or false when there is none.
func PrefixEnd(prefix string) (string, bool) {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1]), true
		}
	}
	return "", false
}

// --- multipart uploads ---

func (s *Store) CreateUpload(ctx context.Context, u Upload) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := bucketExists(tx, u.Bucket); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO uploads(id, bucket, key, headers, created_at) VALUES(?, ?, ?, ?, ?)",
			u.ID, u.Bucket, u.Key, mustJSON(u.Headers), u.CreatedAt.UnixMilli())
		return err
	})
}

func (s *Store) GetUpload(ctx context.Context, bucket, key, id string) (Upload, error) {
	u := Upload{ID: id, Bucket: bucket, Key: key}
	var headers string
	var ms int64
	err := s.db.QueryRowContext(ctx, "SELECT headers, created_at FROM uploads WHERE id = ? AND bucket = ? AND key = ?", id, bucket, key).Scan(&headers, &ms)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	if err != nil {
		return u, err
	}
	u.CreatedAt = time.UnixMilli(ms)
	return u, json.Unmarshal([]byte(headers), &u.Headers)
}

// PutPart stores a part, taking over the caller's reference on its blobs and
// releasing a previous part with the same number.
func (s *Store) PutPart(ctx context.Context, uploadID string, p Part) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var one int
		if err := tx.QueryRow("SELECT 1 FROM uploads WHERE id = ?", uploadID).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if old, err := partBlobIDs(tx, uploadID, p.Number); err == nil {
			if err := addRefs(tx, old, -1); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err := tx.Exec(`INSERT INTO parts(upload_id, number, size, etag, modified_at, blobs) VALUES(?, ?, ?, ?, ?, ?)
			ON CONFLICT(upload_id, number) DO UPDATE SET size = excluded.size, etag = excluded.etag, modified_at = excluded.modified_at, blobs = excluded.blobs`,
			uploadID, p.Number, p.Size, p.ETag, p.ModifiedAt.UnixMilli(), mustJSON(p.BlobIDs))
		return err
	})
}

func partBlobIDs(tx *sql.Tx, uploadID string, number int) ([]int64, error) {
	var raw string
	if err := tx.QueryRow("SELECT blobs FROM parts WHERE upload_id = ? AND number = ?", uploadID, number).Scan(&raw); err != nil {
		return nil, err
	}
	var ids []int64
	return ids, json.Unmarshal([]byte(raw), &ids)
}

func (s *Store) ListParts(ctx context.Context, uploadID string, after, limit int) ([]Part, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT number, size, etag, modified_at, blobs FROM parts WHERE upload_id = ? AND number > ? ORDER BY number LIMIT ?", uploadID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Part
	for rows.Next() {
		var p Part
		var ms int64
		var raw string
		if err := rows.Scan(&p.Number, &p.Size, &p.ETag, &ms, &raw); err != nil {
			return nil, err
		}
		p.ModifiedAt = time.UnixMilli(ms)
		if err := json.Unmarshal([]byte(raw), &p.BlobIDs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CompleteUpload turns the chosen parts into an object. build receives the
// parts in the requested order and fills in the object's ETag and headers.
func (s *Store) CompleteUpload(ctx context.Context, u Upload, numbers []int, build func(parts []Part, obj *Object) error) (Object, error) {
	var obj Object
	err := s.tx(ctx, func(tx *sql.Tx) error {
		all := map[int]Part{}
		rows, err := tx.Query("SELECT number, size, etag, blobs FROM parts WHERE upload_id = ?", u.ID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var p Part
			var raw string
			if err := rows.Scan(&p.Number, &p.Size, &p.ETag, &raw); err != nil {
				rows.Close()
				return err
			}
			if err := json.Unmarshal([]byte(raw), &p.BlobIDs); err != nil {
				rows.Close()
				return err
			}
			all[p.Number] = p
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		chosen := make([]Part, 0, len(numbers))
		var ids []int64
		for _, n := range numbers {
			p, ok := all[n]
			if !ok {
				return ErrInvalidPart
			}
			chosen = append(chosen, p)
			ids = append(ids, p.BlobIDs...)
			delete(all, n)
		}
		for _, unused := range all {
			if err := addRefs(tx, unused.BlobIDs, -1); err != nil {
				return err
			}
		}
		blobs, err := blobsByID(tx, ids)
		if err != nil {
			return err
		}
		obj = Object{Bucket: u.Bucket, Key: u.Key, Headers: u.Headers, Tags: map[string]string{}, ModifiedAt: time.Now(), Blobs: blobs}
		for _, p := range chosen {
			obj.Size += p.Size
		}
		if err := build(chosen, &obj); err != nil {
			return err
		}
		if err := putObject(tx, obj); err != nil {
			return err
		}
		return deleteUpload(tx, u.ID, false)
	})
	return obj, err
}

func (s *Store) AbortUpload(ctx context.Context, bucket, key, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var one int
		if err := tx.QueryRow("SELECT 1 FROM uploads WHERE id = ? AND bucket = ? AND key = ?", id, bucket, key).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		return deleteUpload(tx, id, true)
	})
}

func deleteUpload(tx *sql.Tx, id string, releaseParts bool) error {
	if releaseParts {
		rows, err := tx.Query("SELECT blobs FROM parts WHERE upload_id = ?", id)
		if err != nil {
			return err
		}
		var all []int64
		for rows.Next() {
			var raw string
			var ids []int64
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return err
			}
			if err := json.Unmarshal([]byte(raw), &ids); err != nil {
				rows.Close()
				return err
			}
			all = append(all, ids...)
		}
		rows.Close()
		if err := addRefs(tx, all, -1); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM parts WHERE upload_id = ?", id); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM uploads WHERE id = ?", id)
	return err
}

// ListUploads lists in-progress uploads ordered by key, then upload id.
func (s *Store) ListUploads(ctx context.Context, bucket, prefix, keyMarker, idMarker string, limit int) ([]Upload, error) {
	q := "SELECT id, key, created_at FROM uploads WHERE bucket = ? AND key > ?"
	args := []any{bucket, keyMarker}
	if idMarker != "" {
		q = "SELECT id, key, created_at FROM uploads WHERE bucket = ? AND (key > ? OR (key = ? AND id > ?))"
		args = []any{bucket, keyMarker, keyMarker, idMarker}
	}
	if prefix != "" {
		q += " AND key >= ?"
		args = append(args, prefix)
		if upper, ok := PrefixEnd(prefix); ok {
			q += " AND key < ?"
			args = append(args, upper)
		}
	}
	q += " ORDER BY key, id LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Upload
	for rows.Next() {
		u := Upload{Bucket: bucket}
		var ms int64
		if err := rows.Scan(&u.ID, &u.Key, &ms); err != nil {
			return nil, err
		}
		u.CreatedAt = time.UnixMilli(ms)
		out = append(out, u)
	}
	return out, rows.Err()
}

// --- helpers ---

func mustJSON(v any) string {
	if m, ok := v.(map[string]string); ok && m == nil {
		return "{}"
	}
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain maps and slices are marshalled here
	}
	return string(b)
}

func unmarshalAll(pairs ...any) error {
	for i := 0; i < len(pairs); i += 2 {
		raw := pairs[i].(string)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if err := json.Unmarshal([]byte(raw), pairs[i+1]); err != nil {
			return err
		}
	}
	return nil
}

// --- replicas ---
//
// A replica is a copy of a blob message in a backup account's own channel.
// Blob refs of the Telegram backend are JSON with the message id in "m";
// replicas are keyed by that primary message id.

func (s *Store) AddReplicas(ctx context.Context, account string, primaryToReplica map[int]int) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for p, r := range primaryToReplica {
			if _, err := tx.Exec("INSERT INTO replicas(primary_msg, account, msg_id) VALUES(?, ?, ?) ON CONFLICT DO UPDATE SET msg_id = excluded.msg_id", p, account, r); err != nil {
				return err
			}
		}
		return nil
	})
}

// Replicas maps account name to the replica message of a primary message.
func (s *Store) Replicas(ctx context.Context, primaryMsg int) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT account, msg_id FROM replicas WHERE primary_msg = ?", primaryMsg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var a string
		var m int
		if err := rows.Scan(&a, &m); err != nil {
			return nil, err
		}
		out[a] = m
	}
	return out, rows.Err()
}

func (s *Store) DeleteReplicas(ctx context.Context, account string, replicaMsgs []int) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, m := range replicaMsgs {
			if _, err := tx.Exec("DELETE FROM replicas WHERE account = ? AND msg_id = ?", account, m); err != nil {
				return err
			}
		}
		return nil
	})
}

// MissingReplicas lists primary messages of live blobs that account has no copy of.
func (s *Store) MissingReplicas(ctx context.Context, account string, limit int) ([]int, error) {
	return s.ints(ctx, `SELECT json_extract(b.ref, '$.m') AS m FROM blobs b
		WHERE b.refcount > 0 AND NOT EXISTS (SELECT 1 FROM replicas r WHERE r.primary_msg = json_extract(b.ref, '$.m') AND r.account = ?)
		ORDER BY b.id LIMIT ?`, account, limit)
}

// OrphanReplicas lists replica messages of account whose blob is gone.
func (s *Store) OrphanReplicas(ctx context.Context, account string, limit int) ([]int, error) {
	return s.ints(ctx, `SELECT r.msg_id FROM replicas r WHERE r.account = ? AND NOT EXISTS
		(SELECT 1 FROM blobs b WHERE json_extract(b.ref, '$.m') = r.primary_msg AND b.refcount > 0) LIMIT ?`, account, limit)
}

func (s *Store) ints(ctx context.Context, q string, args ...any) ([]int, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Promote makes account's replicas the primary copies, after the primary
// account is lost. It returns how many live blobs had no copy on account.
func (s *Store) Promote(ctx context.Context, account string) (missing int, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM blobs b WHERE b.refcount > 0 AND NOT EXISTS
			(SELECT 1 FROM replicas r WHERE r.primary_msg = json_extract(b.ref, '$.m') AND r.account = ?)`, account).Scan(&missing); err != nil {
			return err
		}
		// Other backups keep their copies, re-keyed to the new primary message
		// ids. Negative values first, so old and new ids cannot collide mid-update.
		if _, err := tx.Exec(`UPDATE replicas SET primary_msg = -(SELECT p.msg_id FROM replicas p WHERE p.account = ? AND p.primary_msg = replicas.primary_msg)
			WHERE account != ? AND EXISTS (SELECT 1 FROM replicas p WHERE p.account = ? AND p.primary_msg = replicas.primary_msg)`, account, account, account); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM replicas WHERE account != ? AND primary_msg > 0", account); err != nil {
			return err // copies of blobs the new primary does not have cannot be addressed any more
		}
		if _, err := tx.Exec("UPDATE replicas SET primary_msg = -primary_msg WHERE account != ?", account); err != nil {
			return err
		}
		// Document ids are per message; the reader fetches them again for the
		// new message. Other fields (photo size, imported) describe the file.
		if _, err := tx.Exec(`UPDATE blobs SET ref = json_remove(json_set(ref, '$.m', (SELECT r.msg_id FROM replicas r WHERE r.account = ? AND r.primary_msg = json_extract(blobs.ref, '$.m'))), '$.i', '$.h', '$.r')
			WHERE EXISTS (SELECT 1 FROM replicas r WHERE r.account = ? AND r.primary_msg = json_extract(blobs.ref, '$.m'))`, account, account); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM replicas WHERE account = ?", account)
		return err
	})
	return missing, err
}

// ImportObject stores an object whose data is already in the backend as one
// blob. It takes the first key from keys (keys(1), keys(2), ...) that is free,
// so nothing already stored is replaced, and creates the bucket if needed.
func (s *Store) ImportObject(ctx context.Context, obj Object, blobRef string, keys func(n int) string) (Object, error) {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO buckets(name, created_at) VALUES(?, ?) ON CONFLICT DO NOTHING", obj.Bucket, time.Now().UnixMilli()); err != nil {
			return err
		}
		for n := 1; ; n++ {
			obj.Key = keys(n)
			var one int
			err := tx.QueryRow("SELECT 1 FROM objects WHERE bucket = ? AND key = ?", obj.Bucket, obj.Key).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return err
			}
		}
		res, err := tx.Exec("INSERT INTO blobs(ref, size, refcount) VALUES(?, ?, 1)", blobRef, obj.Size)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		obj.Blobs = []Blob{{ID: id, Ref: blobRef, Size: obj.Size}}
		return putObject(tx, obj)
	})
	return obj, err
}

// HasImport reports whether the message was already imported, so a replayed
// channel update does not store the same file twice.
func (s *Store) HasImport(ctx context.Context, msgID int) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM blobs WHERE json_extract(ref, '$.in') = 1 AND json_extract(ref, '$.m') = ? LIMIT 1`, msgID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// DeleteImported deletes the objects made from the given imported messages,
// whose files are gone from the backend. It returns their bucket/key names.
func (s *Store) DeleteImported(ctx context.Context, msgIDs []int) ([]string, error) {
	var deleted []string
	err := s.tx(ctx, func(tx *sql.Tx) error {
		deleted = nil
		for _, id := range msgIDs {
			rows, err := tx.Query(`SELECT DISTINCT o.bucket, o.key FROM blobs b, objects o, json_each(o.blobs) j
				WHERE json_extract(b.ref, '$.in') = 1 AND json_extract(b.ref, '$.m') = ? AND j.value = b.id`, id)
			if err != nil {
				return err
			}
			var names [][2]string
			for rows.Next() {
				var n [2]string
				if err := rows.Scan(&n[0], &n[1]); err != nil {
					rows.Close()
					return err
				}
				names = append(names, n)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			for _, n := range names {
				if err := releaseObject(tx, n[0], n[1]); err != nil {
					return err
				}
				deleted = append(deleted, n[0]+"/"+n[1])
			}
		}
		return nil
	})
	return deleted, err
}

// BucketStats is the size of one bucket.
type BucketStats struct {
	Name    string
	Objects int64
	Bytes   int64
}

// Stats summarizes what the database holds.
type Stats struct {
	Buckets    []BucketStats
	Blobs      int64 // live blobs, i.e. Telegram messages in use
	Garbage    int64 // blobs waiting to be deleted from Telegram
	Incomplete int64 // multipart uploads never completed or aborted
}

func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	rows, err := s.db.QueryContext(ctx, `SELECT b.name, COUNT(o.key), COALESCE(SUM(o.size), 0)
		FROM buckets b LEFT JOIN objects o ON o.bucket = b.name GROUP BY b.name ORDER BY b.name`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var b BucketStats
		if err := rows.Scan(&b.Name, &b.Objects, &b.Bytes); err != nil {
			return st, err
		}
		st.Buckets = append(st.Buckets, b)
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM blobs WHERE refcount > 0),
		(SELECT COUNT(*) FROM blobs WHERE refcount <= 0),
		(SELECT COUNT(*) FROM uploads)`).Scan(&st.Blobs, &st.Garbage, &st.Incomplete)
	return st, err
}

// ObjectsByMessage lists the objects whose data is in the given message of
// the storage channel, with their blobs, oldest first: the first is the
// message's own object, the others are copies still sharing it.
func (s *Store) ObjectsByMessage(ctx context.Context, msgID int) ([]Object, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT o.bucket, o.key FROM blobs b, objects o, json_each(o.blobs) j
		WHERE json_extract(b.ref, '$.m') = ? AND j.value = b.id
		GROUP BY o.bucket, o.key ORDER BY MIN(o.modified_at), o.bucket, o.key`, msgID)
	if err != nil {
		return nil, err
	}
	var names [][2]string
	for rows.Next() {
		var n [2]string
		if err := rows.Scan(&n[0], &n[1]); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(names))
	for _, n := range names {
		obj, err := s.GetObject(ctx, n[0], n[1])
		if errors.Is(err, ErrNotFound) {
			continue // deleted meanwhile
		}
		if err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	return out, nil
}

// ReplicaCounts tells how many live blobs each account holds a copy of.
func (s *Store) ReplicaCounts(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.account, COUNT(*) FROM replicas r
		JOIN blobs b ON json_extract(b.ref, '$.m') = r.primary_msg WHERE b.refcount > 0 GROUP BY r.account`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var name string
		var n int64
		if err := rows.Scan(&name, &n); err != nil {
			return nil, err
		}
		out[name] = n
	}
	return out, rows.Err()
}

// AccountUsage is how much live data one backend account holds.
type AccountUsage struct {
	Blobs int64
	Bytes int64
}

// UsageByAccount groups live blobs by the account in their ref's "a" field.
func (s *Store) UsageByAccount(ctx context.Context) (map[string]AccountUsage, error) {
	// A blob counts in its own account and in every account holding a copy
	// ("c" in MEGA refs; TeleS3 refs have none).
	rows, err := s.db.QueryContext(ctx, `SELECT a, COUNT(*), COALESCE(SUM(size), 0) FROM (
			SELECT COALESCE(json_extract(ref, '$.a'), '') AS a, size FROM blobs WHERE refcount > 0
			UNION ALL
			SELECT json_extract(c.value, '$.a'), b.size
			FROM blobs b, json_each(CASE WHEN json_valid(b.ref) THEN b.ref ELSE '{}' END, '$.c') c
			WHERE b.refcount > 0
		) GROUP BY a`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]AccountUsage{}
	for rows.Next() {
		var name string
		var u AccountUsage
		if err := rows.Scan(&name, &u.Blobs, &u.Bytes); err != nil {
			return nil, err
		}
		out[name] = u
	}
	return out, rows.Err()
}
