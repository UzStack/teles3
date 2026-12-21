package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"teles3/internal/mega"
	"teles3/internal/meta"
)

const (
	// replicateWorkers copy blobs at the same time. Each copy is a few MEGA
	// API calls, not a transfer, so a few are enough, and many at once would
	// look like abuse to MEGA.
	replicateWorkers = 4
	// replicatePause is the wait between passes over all blobs. A pass also
	// repairs blobs that lost a copy when an account was blocked.
	replicatePause = time.Minute
)

// replicate keeps every live blob in copies accounts. New blobs are copied
// on the next pass, so an upload never waits for its copies.
func replicate(ctx context.Context, store *meta.Store, ms *mega.Store, copies int, log *slog.Logger) {
	if copies <= 1 {
		return
	}
	lastLost := 0
	for {
		made, failed, lost, lastErr := replicatePass(ctx, store, ms, copies)
		if lost != lastLost && ctx.Err() == nil {
			// Logged when the number changes, not every pass: these stay
			// until their account can sign in again.
			log.Error("blobs with no readable copy: their files cannot be read", "blobs", lost)
			lastLost = lost
		}
		switch {
		case failed > 0 && ctx.Err() == nil:
			log.Warn("blob copies", "made", made, "blobs_still_short", failed, "last_err", lastErr)
		case made > 0:
			log.Info("blob copies made", "copies", made)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(replicatePause):
		}
	}
}

// replicatePass copies what is short and reports how many copies it made,
// how many blobs are still short and the last error, logged once per pass
// rather than once per blob.
func replicatePass(ctx context.Context, store *meta.Store, ms *mega.Store, copies int) (made, failed, lost int, lastErr error) {
	var mu sync.Mutex
	work := make(chan meta.Blob)
	var wg sync.WaitGroup
	for range replicateWorkers {
		wg.Go(func() {
			for b := range work {
				n, err := replicateBlob(ctx, store, ms, b, copies)
				mu.Lock()
				made += n
				switch {
				case errors.Is(err, mega.ErrNoCopyLeft):
					lost++
				case err != nil:
					failed++
					lastErr = err
				}
				mu.Unlock()
			}
		})
	}
	var after int64
	for ctx.Err() == nil {
		page, err := store.LiveBlobs(ctx, after, 500)
		if err != nil {
			lastErr = err
			break
		}
		if len(page) == 0 {
			break
		}
		for _, b := range page {
			if n, err := ms.Healthy(b.Ref); err == nil && n >= copies {
				continue
			}
			select {
			case work <- b:
			case <-ctx.Done():
			}
		}
		after = page[len(page)-1].ID
	}
	close(work)
	wg.Wait()
	return made, failed, lost, lastErr
}

// replicateBlob copies one blob and saves the new ref. It returns how many
// copies it added.
func replicateBlob(ctx context.Context, store *meta.Store, ms *mega.Store, b meta.Blob, copies int) (int, error) {
	before, _ := ms.Healthy(b.Ref)
	ref, err := ms.Replicate(ctx, b.Ref, b.Size, copies)
	if ref == b.Ref {
		return 0, err
	}
	// Saving with a fresh context: copies made but not recorded would be
	// lost space in MEGA.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	ok, serr := store.ReplaceBlobRef(sctx, b.ID, b.Ref, ref)
	if serr != nil || !ok {
		// Deleted meanwhile: the garbage collector may have taken the old
		// ref, so the new copies are removed here.
		if derr := ms.DropAdded(b.Ref, ref); derr != nil {
			return 0, derr
		}
		return 0, serr
	}
	after, _ := ms.Healthy(ref)
	return after - before, err
}
