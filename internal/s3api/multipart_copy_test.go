package s3api

import (
	"testing"

	"teles3/internal/meta"
)

func TestWholeBlobs(t *testing.T) {
	blobs := []meta.Blob{{ID: 1, Size: 10}, {ID: 2, Size: 10}, {ID: 3, Size: 5}}
	cases := []struct {
		start, length int64
		want          []int64
	}{
		{0, 25, []int64{1, 2, 3}},
		{10, 10, []int64{2}},
		{10, 15, []int64{2, 3}},
		{0, 10, []int64{1}},
		{5, 10, nil}, // starts inside a blob
		{0, 15, nil}, // ends inside a blob
		{20, 3, nil}, // part of the last blob
	}
	for _, c := range cases {
		got := wholeBlobs(blobs, c.start, c.length)
		if len(got) != len(c.want) {
			t.Fatalf("wholeBlobs(%d, %d) = %v, want %v", c.start, c.length, got, c.want)
		}
		for i := range got {
			if got[i].ID != c.want[i] {
				t.Fatalf("wholeBlobs(%d, %d) = %v, want %v", c.start, c.length, got, c.want)
			}
		}
	}
}
