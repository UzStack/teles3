package meta

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func refcount(t *testing.T, s *Store, id int64) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT refcount FROM blobs WHERE id = ?", id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBlobReferencesFollowObjects(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	if err := s.CreateBucket(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	b1, _ := s.AddBlob(ctx, "r1", 10)
	if err := s.PutObject(ctx, Object{Bucket: "b", Key: "k", Size: 10, ETag: "e", ModifiedAt: time.Now(), Blobs: []Blob{b1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CopyObject(ctx, "b", "k", "b", "copy", func(*Object) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := refcount(t, s, b1.ID); got != 2 {
		t.Fatalf("after copy refcount=%d, want 2", got)
	}
	// Overwriting the original keeps the copy's reference alive.
	b2, _ := s.AddBlob(ctx, "r2", 5)
	if err := s.PutObject(ctx, Object{Bucket: "b", Key: "k", Size: 5, ETag: "e2", ModifiedAt: time.Now(), Blobs: []Blob{b2}}); err != nil {
		t.Fatal(err)
	}
	if got := refcount(t, s, b1.ID); got != 1 {
		t.Fatalf("after overwrite refcount=%d, want 1", got)
	}
	if err := s.DeleteObject(ctx, "b", "copy"); err != nil {
		t.Fatal(err)
	}
	garbage, err := s.GarbageBlobs(ctx, 10)
	if err != nil || len(garbage) != 1 || garbage[0].ID != b1.ID {
		t.Fatalf("garbage=%v err=%v, want only blob %d", garbage, err, b1.ID)
	}
	if err := s.DeleteBucket(ctx, "b"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("delete non-empty bucket: %v", err)
	}
}

func TestCopyOntoItselfKeepsBlobs(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	s.CreateBucket(ctx, "b")
	b1, _ := s.AddBlob(ctx, "r1", 10)
	s.PutObject(ctx, Object{Bucket: "b", Key: "k", Size: 10, ETag: "e", ModifiedAt: time.Now(), Blobs: []Blob{b1}})
	if _, err := s.CopyObject(ctx, "b", "k", "b", "k", func(o *Object) error { o.Headers = map[string]string{"x": "y"}; return nil }); err != nil {
		t.Fatal(err)
	}
	if got := refcount(t, s, b1.ID); got != 1 {
		t.Fatalf("refcount=%d, want 1", got)
	}
	obj, err := s.GetObject(ctx, "b", "k")
	if err != nil || obj.Headers["x"] != "y" || len(obj.Blobs) != 1 {
		t.Fatalf("obj=%+v err=%v", obj, err)
	}
}

func TestMultipartCompleteReleasesUnusedParts(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	s.CreateBucket(ctx, "b")
	u := Upload{ID: "u1", Bucket: "b", Key: "k", Headers: map[string]string{}, CreatedAt: time.Now()}
	if err := s.CreateUpload(ctx, u); err != nil {
		t.Fatal(err)
	}
	var blobs []Blob
	for n := 1; n <= 3; n++ {
		b, _ := s.AddBlob(ctx, "r", 7)
		blobs = append(blobs, b)
		if err := s.PutPart(ctx, "u1", Part{Number: n, Size: 7, ETag: "aa", ModifiedAt: time.Now(), BlobIDs: []int64{b.ID}}); err != nil {
			t.Fatal(err)
		}
	}
	// Re-uploading part 1 releases its first blob.
	b1b, _ := s.AddBlob(ctx, "r", 7)
	s.PutPart(ctx, "u1", Part{Number: 1, Size: 7, ETag: "aa", ModifiedAt: time.Now(), BlobIDs: []int64{b1b.ID}})
	if got := refcount(t, s, blobs[0].ID); got != 0 {
		t.Fatalf("replaced part refcount=%d", got)
	}
	obj, err := s.CompleteUpload(ctx, u, []int{1, 3}, func(parts []Part, o *Object) error { o.ETag = "x-2"; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if obj.Size != 14 || len(obj.Blobs) != 2 || obj.Blobs[0].ID != b1b.ID || obj.Blobs[1].ID != blobs[2].ID {
		t.Fatalf("object %+v", obj)
	}
	if got := refcount(t, s, blobs[1].ID); got != 0 {
		t.Fatalf("unused part refcount=%d, want 0", got)
	}
	if _, err := s.GetUpload(ctx, "b", "k", "u1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("upload still exists: %v", err)
	}
}

func TestPrefixEnd(t *testing.T) {
	for in, want := range map[string]string{"a/": "a0", "ab": "ac", "a\xff": "b"} {
		if got, ok := PrefixEnd(in); !ok || got != want {
			t.Errorf("PrefixEnd(%q)=%q,%v want %q", in, got, ok, want)
		}
	}
	if _, ok := PrefixEnd("\xff\xff"); ok {
		t.Error("PrefixEnd of all 0xff must not exist")
	}
}

func TestPromoteRekeysBlobsAndOtherReplicas(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	b1, _ := s.AddBlob(ctx, `{"m":5,"i":1,"h":2}`, 10)
	b2, _ := s.AddBlob(ctx, `{"m":9,"i":3,"h":4}`, 10)
	s.AddBlob(ctx, `{"m":11}`, 10) // no copy on the backup
	// Backup "bk" maps 5->9 and 9->12: the new ids overlap old ones on purpose.
	if err := s.AddReplicas(ctx, "bk", map[int]int{5: 9, 9: 12}); err != nil {
		t.Fatal(err)
	}
	s.AddReplicas(ctx, "other", map[int]int{5: 100, 9: 101, 11: 102})
	missing, err := s.Promote(ctx, "bk")
	if err != nil || missing != 1 {
		t.Fatalf("missing=%d err=%v", missing, err)
	}
	blobs, _ := blobsByIDForTest(s, b1.ID, b2.ID)
	if blobs[0] != `{"m":9}` || blobs[1] != `{"m":12}` {
		t.Fatalf("refs %v", blobs)
	}
	if r, _ := s.Replicas(ctx, 9); r["other"] != 100 || len(r) != 1 {
		t.Fatalf("replicas of 9: %v", r)
	}
	if r, _ := s.Replicas(ctx, 12); r["other"] != 101 {
		t.Fatalf("replicas of 12: %v", r)
	}
}

func blobsByIDForTest(s *Store, ids ...int64) ([]string, error) {
	var out []string
	for _, id := range ids {
		var ref string
		if err := s.db.QueryRow("SELECT ref FROM blobs WHERE id = ?", id).Scan(&ref); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, nil
}

func TestImportObjectKeepsExistingAndDeletesWithMessage(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	keys := func(n int) string {
		if n == 1 {
			return "a.mp4"
		}
		return "a (" + string(rune('0'+n)) + ").mp4"
	}
	obj := Object{Bucket: "inbox", Size: 5, ETag: "e", ModifiedAt: time.Now()}
	first, err := s.ImportObject(ctx, obj, `{"m":7,"in":true}`, keys)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.ImportObject(ctx, obj, `{"m":8,"in":true}`, keys)
	if err != nil {
		t.Fatal(err)
	}
	if first.Key != "a.mp4" || second.Key != "a (2).mp4" {
		t.Fatalf("keys %q %q", first.Key, second.Key)
	}
	if done, err := s.HasImport(ctx, 7); err != nil || !done {
		t.Fatalf("HasImport(7) = %v, %v", done, err)
	}
	if done, _ := s.HasImport(ctx, 9); done {
		t.Fatal("message 9 was never imported")
	}
	// A copy shares the blob and goes with it: its bytes are gone too.
	if _, err := s.CopyObject(ctx, "inbox", "a.mp4", "inbox", "copy", func(*Object) error { return nil }); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.DeleteImported(ctx, []int{7, 99})
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 2 {
		t.Fatalf("deleted %v", deleted)
	}
	if _, err := s.GetObject(ctx, "inbox", "a.mp4"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a.mp4 still there: %v", err)
	}
	if _, err := s.GetObject(ctx, "inbox", "a (2).mp4"); err != nil {
		t.Fatalf("other import removed: %v", err)
	}
	if refcount(t, s, first.Blobs[0].ID) != 0 {
		t.Fatal("blob of deleted message still referenced")
	}
}

func TestDeleteImportedIgnoresUploadedBlobs(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	if err := s.CreateBucket(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	b, _ := s.AddBlob(ctx, `{"m":7}`, 1)
	if err := s.PutObject(ctx, Object{Bucket: "b", Key: "k", Size: 1, ETag: "e", ModifiedAt: time.Now(), Blobs: []Blob{b}}); err != nil {
		t.Fatal(err)
	}
	// Backups may still hold an uploaded blob: losing its message is no reason to drop the object.
	if deleted, err := s.DeleteImported(ctx, []int{7}); err != nil || len(deleted) != 0 {
		t.Fatalf("deleted %v, %v", deleted, err)
	}
}

func TestSharedCopiesSplit(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	if err := s.CreateBucket(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	blob, _ := s.AddBlob(ctx, `{"m":7}`, 10)
	old := time.Now().Add(-time.Hour)
	if err := s.PutObject(ctx, Object{Bucket: "b", Key: "orig", Size: 10, ETag: "e", ModifiedAt: old, Blobs: []Blob{blob}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CopyObject(ctx, "b", "orig", "b", "copy", func(o *Object) error { o.ModifiedAt = old.Add(time.Minute); return nil }); err != nil {
		t.Fatal(err)
	}
	// A move: copy then delete. Nothing is left to split.
	if _, err := s.CopyObject(ctx, "b", "copy", "b", "moved", func(*Object) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteObject(ctx, "b", "moved"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.SharedCopies(ctx, time.Now().Add(-2*time.Hour), 10); len(got) != 0 {
		t.Fatalf("copies newer than the cutoff listed: %v", got)
	}
	got, err := s.SharedCopies(ctx, time.Now(), 10)
	if err != nil || len(got) != 1 || got[0].Key != "copy" || got[0].Blob.ID != blob.ID {
		t.Fatalf("shared copies = %+v, %v (the oldest user keeps the blob)", got, err)
	}
	ok, err := s.ReplaceBlob(ctx, "b", "copy", blob.ID, `{"m":8}`, 10)
	if err != nil || !ok {
		t.Fatalf("replace: %v %v", ok, err)
	}
	if refcount(t, s, blob.ID) != 1 {
		t.Fatal("source blob must keep exactly the original's reference")
	}
	copyObj, _ := s.GetObject(ctx, "b", "copy")
	if copyObj.Blobs[0].Ref != `{"m":8}` || copyObj.ETag != "e" {
		t.Fatalf("copy after split: %+v", copyObj)
	}
	if got, _ := s.SharedCopies(ctx, time.Now(), 10); len(got) != 0 {
		t.Fatalf("still shared: %v", got)
	}
	if ok, _ := s.ReplaceBlob(ctx, "b", "copy", blob.ID, `{"m":9}`, 10); ok {
		t.Fatal("replaced a blob the object no longer uses")
	}
}
