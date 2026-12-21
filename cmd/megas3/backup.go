package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"teles3/internal/mega"
	"teles3/internal/meta"
)

// backupAtKey records when the last metadata backup reached MEGA.
const backupAtKey = "backup_at"

// backuper keeps snapshots of the metadata database in every MEGA account:
// without it the blobs in MEGA cannot be put back together.
type backuper struct {
	store *meta.Store
	mega  *mega.Store
	dir   string
	log   *slog.Logger

	mu          sync.Mutex
	initialized bool
	lastChanges int64
}

func (b *backuper) loop(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := b.backupIfChanged(ctx); err != nil && ctx.Err() == nil {
			b.log.Error("metadata backup failed", "err", err)
		}
	}
}

func (b *backuper) backupIfChanged(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.initialized {
		// Back up at least once per run, then only after changes.
		b.initialized, b.lastChanges = true, -1
	}
	if b.store.Changes() == b.lastChanges {
		return nil
	}
	path := filepath.Join(b.dir, "meta-backup.db")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := b.store.Snapshot(ctx, path); err != nil {
		return err
	}
	defer os.Remove(path)
	if err := b.mega.UploadBackup(ctx, path); err != nil {
		return err
	}
	if err := b.store.SetSetting(ctx, backupAtKey, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	// Recording the backup is itself a change; it must not cause another backup.
	b.lastChanges = b.store.Changes()
	b.log.Info("metadata backed up to MEGA")
	return nil
}
