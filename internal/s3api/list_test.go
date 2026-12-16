package s3api

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"teles3/internal/meta"
)

func testServer(t *testing.T, keys ...string) *Server {
	t.Helper()
	ctx := context.Background()
	m, err := meta.Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	if err := m.CreateBucket(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if err := m.PutObject(ctx, meta.Object{Bucket: "b", Key: k, ETag: "e", ModifiedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	return New(Config{ChunkSize: 1 << 20}, m, nil)
}

func listKeys(l listing) (keys, prefixes []string) {
	for _, o := range l.objects {
		keys = append(keys, o.Key)
	}
	return keys, l.prefixes
}

func TestListDelimiterAndPaging(t *testing.T) {
	s := testServer(t, "a.txt", "dir/1", "dir/2", "dir/sub/3", "dir2/x", "z")
	ctx := context.Background()

	l, err := s.list(ctx, "b", "", "/", "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	keys, prefixes := listKeys(l)
	if !reflect.DeepEqual(keys, []string{"a.txt", "z"}) || !reflect.DeepEqual(prefixes, []string{"dir/", "dir2/"}) || l.truncated {
		t.Fatalf("keys=%v prefixes=%v truncated=%v", keys, prefixes, l.truncated)
	}

	// Page through with max-keys 1: every page resumes after the last entry.
	var all []string
	marker := ""
	for i := 0; i < 10; i++ {
		l, err := s.list(ctx, "b", "", "/", marker, 1)
		if err != nil {
			t.Fatal(err)
		}
		k, p := listKeys(l)
		all = append(append(all, k...), p...)
		if !l.truncated {
			break
		}
		marker = l.last
	}
	if want := []string{"a.txt", "dir/", "dir2/", "z"}; !reflect.DeepEqual(all, want) {
		t.Fatalf("paged %v, want %v", all, want)
	}

	l, _ = s.list(ctx, "b", "dir/", "/", "", 1000)
	keys, prefixes = listKeys(l)
	if !reflect.DeepEqual(keys, []string{"dir/1", "dir/2"}) || !reflect.DeepEqual(prefixes, []string{"dir/sub/"}) {
		t.Fatalf("under dir/: keys=%v prefixes=%v", keys, prefixes)
	}

	l, _ = s.list(ctx, "b", "", "", "dir/2", 2)
	keys, _ = listKeys(l)
	if !reflect.DeepEqual(keys, []string{"dir/sub/3", "dir2/x"}) || !l.truncated {
		t.Fatalf("after marker: %v truncated=%v", keys, l.truncated)
	}
}

func TestParseRange(t *testing.T) {
	cases := []struct {
		header        string
		start, length int64
		ok            bool
		err           *APIError
	}{
		{"bytes=0-9", 0, 10, true, nil},
		{"bytes=90-", 90, 10, true, nil},
		{"bytes=-5", 95, 5, true, nil},
		{"bytes=50-1000", 50, 50, true, nil},
		{"bytes=100-", 0, 0, false, errInvalidRange},
		{"bytes=0-1,5-6", 0, 0, false, nil},
		{"items=0-1", 0, 0, false, nil},
	}
	for _, c := range cases {
		start, length, ok, err := parseRange(c.header, 100)
		if start != c.start || length != c.length || ok != c.ok || err != c.err {
			t.Errorf("%s: got %d,%d,%v,%v", c.header, start, length, ok, err)
		}
	}
}
