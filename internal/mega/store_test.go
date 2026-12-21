package mega

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	gomega "github.com/t3rm1n4l/go-mega"
)

// fakeFile serves pieces the way MEGA splits a file: 128 KiB, 256 KiB, ...
// up to 1 MiB, then 1 MiB each. It uses small sizes to keep the test fast.
type fakeFile struct {
	data   []byte
	starts []int64
	fail   int
}

func newFakeFile(size int) *fakeFile {
	f := &fakeFile{data: make([]byte, size), fail: -1}
	for i := range f.data {
		f.data[i] = byte(i * 7)
	}
	for p, i := int64(0), 1; p < int64(size); i++ {
		f.starts = append(f.starts, p)
		p += int64(min(i, 4) * 10)
	}
	return f
}

func (f *fakeFile) Chunks() int { return len(f.starts) }

func (f *fakeFile) ChunkLocation(id int) (int64, int, error) {
	end := int64(len(f.data))
	if id+1 < len(f.starts) {
		end = f.starts[id+1]
	}
	return f.starts[id], int(end - f.starts[id]), nil
}

func (f *fakeFile) DownloadChunk(id int) ([]byte, error) {
	if id == f.fail {
		return nil, errors.New("boom")
	}
	pos, n, _ := f.ChunkLocation(id)
	return append([]byte(nil), f.data[pos:pos+int64(n)]...), nil
}

func TestReadPiecesEveryRange(t *testing.T) {
	f := newFakeFile(173)
	for _, workers := range []int{1, 3} {
		for off := 0; off < len(f.data); off += 9 {
			for _, n := range []int{1, 10, 37, len(f.data) - off} {
				if off+n > len(f.data) {
					continue
				}
				var buf bytes.Buffer
				if err := readPieces(context.Background(), f, int64(off), int64(n), workers, &buf); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(buf.Bytes(), f.data[off:off+n]) {
					t.Fatalf("workers=%d off=%d n=%d: wrong bytes", workers, off, n)
				}
			}
		}
	}
}

func TestReadPiecesFailure(t *testing.T) {
	f := newFakeFile(173)
	f.fail = 2
	var buf bytes.Buffer
	if err := readPieces(context.Background(), f, 0, 173, 2, &buf); err == nil {
		t.Fatal("a failed piece must fail the read")
	}
	if _, err := pieceAt(f, 173); err == nil {
		t.Fatal("past the end must fail")
	}
}

func TestPickTakesMostFreeAndReserves(t *testing.T) {
	gib := int64(1 << 30)
	s := &Store{accounts: map[string]*account{
		"a": {name: "a", total: 20 * gib, used: 15 * gib},
		"b": {name: "b", total: 20 * gib, used: 10 * gib},
	}, names: []string{"a", "b"}}
	first, err := s.pick(6*gib, nil)
	if err != nil || first.name != "b" {
		t.Fatalf("first = %v, %v", first, err)
	}
	// b now has 4 GiB minus the spare free, a has 5 GiB minus the spare.
	second, err := s.pick(3*gib, nil)
	if err != nil || second.name != "a" {
		t.Fatalf("second = %v, %v", second, err)
	}
	if _, err := s.pick(5*gib, nil); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("no account has 5 GiB left: %v", err)
	}
}

func TestBackupNames(t *testing.T) {
	at := time.Date(2026, 12, 21, 9, 30, 5, 0, time.UTC)
	name := backupName(at)
	got, ok := backupAt(name)
	if !ok || !got.Equal(at) {
		t.Fatalf("%s -> %v %v", name, got, ok)
	}
	for _, other := range []string{"blob-ab.bin", "meta-x.db", "meta-20261221T093005Z.db.tmp"} {
		if _, ok := backupAt(other); ok {
			t.Fatalf("%s is not a backup", other)
		}
	}
}

func TestSessionsOnDisk(t *testing.T) {
	dir := t.TempDir()
	if err := SaveSession(dir, "one", Session{Email: "a@b.c", SID: "sid", Key: []byte{1, 2}}); err != nil {
		t.Fatal(err)
	}
	if names, err := Accounts(dir); err != nil || len(names) != 1 || names[0] != "one" {
		t.Fatalf("accounts = %v %v", names, err)
	}
	s, err := LoadSession(dir, "one")
	if err != nil || s.SID != "sid" || !bytes.Equal(s.Key, []byte{1, 2}) {
		t.Fatalf("session = %+v %v", s, err)
	}
	if _, err := LoadSession(dir, "two"); err == nil {
		t.Fatal("missing session must fail")
	}
	if err := RemoveSession(dir, "one"); err != nil {
		t.Fatal(err)
	}
	if names, _ := Accounts(dir); len(names) != 0 {
		t.Fatalf("accounts after remove = %v", names)
	}
}

// expiringFile fails every piece from failFrom on, like a MEGA download URL
// that stopped working mid-read.
type expiringFile struct {
	*fakeFile
	failFrom int
}

func (e expiringFile) DownloadChunk(id int) ([]byte, error) {
	if id >= e.failFrom {
		return nil, errors.New("Http Status: 403 Forbidden")
	}
	return e.fakeFile.DownloadChunk(id)
}

func TestReadFreshResumesWithNewURL(t *testing.T) {
	f := newFakeFile(173)
	var opens []bool
	open := func(fresh bool) (pieceSource, error) {
		opens = append(opens, fresh)
		if !fresh {
			return expiringFile{f, 3}, nil // the cached URL dies after 3 pieces
		}
		return f, nil
	}
	var buf bytes.Buffer
	if err := readFresh(context.Background(), open, 5, 160, 1, &buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), f.data[5:165]) {
		t.Fatal("resumed read returned wrong bytes")
	}
	if len(opens) != 2 || opens[0] || !opens[1] {
		t.Fatalf("opens = %v, want cached then fresh", opens)
	}

	dead := func(bool) (pieceSource, error) { return expiringFile{f, 0}, nil }
	if err := readFresh(context.Background(), dead, 0, 10, 1, &bytes.Buffer{}); err == nil {
		t.Fatal("a URL that never works must fail after the attempts")
	}
}

func TestPermanentOpenError(t *testing.T) {
	for err, want := range map[error]bool{
		gomega.EBLOCKED:                            true,
		fmt.Errorf("x: %w", errSessionClosed):      true,
		os.ErrNotExist:                             true,
		errors.New("unexpected end of JSON input"): false,
		gomega.ERATELIMIT:                          false,
	} {
		if permanentOpenError(err) != want {
			t.Errorf("%v: want %v", err, want)
		}
	}
}

func TestDownAccountIsNotPicked(t *testing.T) {
	s := &Store{opts: Options{Logger: slog.New(slog.DiscardHandler)}, accounts: map[string]*account{}}
	for _, n := range []string{"a", "b"} {
		s.accounts[n] = &account{name: n, total: 20 << 30}
		s.names = append(s.names, n)
	}
	s.accounts["b"].used = 10 << 30 // a is emptier
	s.markDown(s.accounts["a"], gomega.EBLOCKED)
	got, err := s.pick(1<<20, nil)
	if err != nil || got.name != "b" {
		t.Fatalf("picked %v, %v; want b", got, err)
	}
	if !accountDown(fmt.Errorf("x: %w", gomega.EBLOCKED)) || accountDown(errors.New("timeout")) {
		t.Fatal("accountDown")
	}
}

func TestDeleteSkipsLostAccounts(t *testing.T) {
	s := &Store{accounts: map[string]*account{}, downloads: map[string]cachedDownload{},
		lost: map[string]bool{"main": true}, known: map[string]bool{"main": true, "later": true}}
	ctx := context.Background()
	// Blocked, and removed altogether: nothing can be deleted there.
	if err := s.Delete(ctx, []string{`{"a":"main","h":"x"}`, `{"a":"gone","h":"y"}`}); err != nil {
		t.Fatalf("lost and removed accounts must be skipped: %v", err)
	}
	// Failed to sign in for now: kept as an error so it is tried again.
	if err := s.Delete(ctx, []string{`{"a":"later","h":"z"}`}); err == nil {
		t.Fatal("an account that may sign in again must not be skipped")
	}
}
