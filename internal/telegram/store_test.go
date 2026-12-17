package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamWindowsOrderAndOffsets(t *testing.T) {
	blob := make([]byte, 3*windowSize+12345)
	for i := range blob {
		blob[i] = byte(i * 7)
	}
	var running, peak atomic.Int32
	fetch := func(ctx context.Context, turn int, off, n int64) ([]byte, error) {
		if off%partAlign != 0 {
			t.Errorf("window offset %d not aligned", off)
		}
		cur := running.Add(1)
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		// Later windows finish first, so ordering is really exercised.
		time.Sleep(time.Duration(5-turn%5) * time.Millisecond)
		running.Add(-1)
		return blob[off : off+n], nil
	}
	for _, c := range []struct{ off, n int64 }{{0, int64(len(blob))}, {1000, 5}, {windowSize - 3, 10}, {700_000, 2*windowSize + 1}} {
		var out bytes.Buffer
		if err := streamWindows(context.Background(), c.off, c.n, 3, &out, fetch); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out.Bytes(), blob[c.off:c.off+c.n]) {
			t.Fatalf("range %d+%d: wrong bytes", c.off, c.n)
		}
	}
	if peak.Load() > 3 {
		t.Fatalf("%d windows in flight, limit 3", peak.Load())
	}
}

func TestStreamWindowsStopsOnError(t *testing.T) {
	boom := errors.New("boom")
	var calls atomic.Int32
	fetch := func(ctx context.Context, turn int, off, n int64) ([]byte, error) {
		calls.Add(1)
		if turn == 1 {
			return nil, boom
		}
		return make([]byte, n), nil
	}
	var out bytes.Buffer
	err := streamWindows(context.Background(), 0, 20*windowSize, 2, &out, fetch)
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	if out.Len() != windowSize {
		t.Fatalf("wrote %d bytes before the failed window, want %d", out.Len(), windowSize)
	}
	if calls.Load() > 5 {
		t.Fatalf("kept downloading after the error: %d calls", calls.Load())
	}
}

func TestSourceOrderRotatesAccounts(t *testing.T) {
	got := sourceOrder(3, 4)
	if want := []int{1, 2, 0}; len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("order %v, want %v", got, want)
	}
}

func TestAcquireUploaderSpreadsLoad(t *testing.T) {
	s := &Store{busy: make([]int, 3)}
	var got []int
	for range 6 {
		got = append(got, s.acquireUploader())
	}
	if want := []int{0, 1, 2, 0, 1, 2}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("picked %v, want %v", got, want)
	}
	s.releaseUploader(1)
	if i := s.acquireUploader(); i != 1 {
		t.Fatalf("picked %d after account 1 freed up, want 1", i)
	}
}

func TestSourceSlotsShareWindows(t *testing.T) {
	slots := sourceSlots(3, 8)
	count := map[int]int{}
	for len(slots) > 0 {
		count[<-slots]++
	}
	if count[0] != 3 || count[1] != 3 || count[2] != 3 {
		t.Fatalf("slots per source %v, want 3 each", count)
	}
}
