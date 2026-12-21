package mega

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	gomega "github.com/t3rm1n4l/go-mega"
)

const (
	backupPrefix = "meta-"
	backupSuffix = ".db"
	backupTime   = "20060102T150405Z"
	// keepBackups is how many metadata backups each account keeps.
	keepBackups = 3
)

func backupName(at time.Time) string {
	return backupPrefix + at.UTC().Format(backupTime) + backupSuffix
}

func backupAt(name string) (time.Time, bool) {
	s, ok := strings.CutPrefix(name, backupPrefix)
	if !ok {
		return time.Time{}, false
	}
	s, ok = strings.CutSuffix(s, backupSuffix)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(backupTime, s)
	return t, err == nil
}

type backupFile struct {
	node *gomega.Node
	at   time.Time
}

// backups lists the account's metadata backups, newest first.
func (a *account) backups() ([]backupFile, error) {
	children, err := a.m.FS.GetChildren(a.folder)
	if err != nil {
		return nil, err
	}
	var out []backupFile
	for _, c := range children {
		if t, ok := backupAt(c.GetName()); ok && c.GetType() == gomega.FILE {
			out = append(out, backupFile{c, t})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].at.After(out[j].at) })
	return out, nil
}

// UploadBackup copies the metadata database snapshot at path to every
// account and drops each account's older backups beyond the last few. Every
// account gets one: a lost server can then be restored from any of them.
func (s *Store) UploadBackup(ctx context.Context, path string) error {
	name := backupName(time.Now())
	var errs []error
	for _, accountName := range s.names {
		if err := s.backupTo(ctx, s.accounts[accountName], path, name); err != nil {
			errs = append(errs, fmt.Errorf("account %s: %w", accountName, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Store) backupTo(ctx context.Context, a *account, path, name string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if _, err := s.upload(ctx, a, a.folder, name, f, info.Size()); err != nil {
		return err
	}
	old, err := a.backups()
	if err != nil {
		return err
	}
	for i := keepBackups; i < len(old); i++ {
		if err := a.m.Delete(old[i].node, true); err != nil && !errors.Is(err, gomega.ENOENT) {
			return err
		}
	}
	return nil
}

// DownloadLatestBackup writes the newest metadata backup found in any
// account to path, checking it against MEGA's MAC, and tells when and where
// it was made.
func (s *Store) DownloadLatestBackup(ctx context.Context, path string) (at time.Time, from string, err error) {
	var best *backupFile
	var bestAccount *account
	for _, name := range s.names {
		a := s.accounts[name]
		list, err := a.backups()
		if err != nil {
			return at, "", fmt.Errorf("account %s: %w", name, err)
		}
		if len(list) > 0 && (best == nil || list[0].at.After(best.at)) {
			best, bestAccount = &list[0], a
		}
	}
	if best == nil {
		return at, "", fmt.Errorf("no metadata backup in the %s folder of any account", FolderName)
	}
	d, err := bestAccount.m.NewDownload(best.node)
	if err != nil {
		return at, "", err
	}
	tmp := path + ".download"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return at, "", err
	}
	defer os.Remove(tmp)
	err = readPieces(ctx, d, 0, best.node.GetSize(), s.opts.Workers, f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = d.Finish() // the whole file was read, so its MAC can be checked
	}
	if err != nil {
		return at, "", err
	}
	return best.at, bestAccount.name, os.Rename(tmp, path)
}
