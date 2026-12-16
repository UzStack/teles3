// Package blob defines where object bytes are kept. A blob is one chunk of an
// object, identified by an opaque backend reference.
package blob

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

type Store interface {
	// Put stores exactly size bytes read from r and returns the blob reference.
	Put(ctx context.Context, r io.Reader, size int64) (ref string, err error)
	// ReadRange writes length bytes of the blob, starting at offset, to w.
	ReadRange(ctx context.Context, ref string, blobSize, offset, length int64, w io.Writer) error
	// Delete removes blobs; references that are already gone are not an error.
	Delete(ctx context.Context, refs []string) error
}

// Disk keeps blobs as files in a directory. It is meant for tests and for
// trying the S3 API without a Telegram account.
type Disk struct {
	Dir string
}

var diskRef = regexp.MustCompile(`^[0-9a-f]{32}$`)

func NewDisk(dir string) (*Disk, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Disk{Dir: dir}, nil
}

func (d *Disk) path(ref string) (string, error) {
	if !diskRef.MatchString(ref) {
		return "", fmt.Errorf("invalid disk blob ref %q", ref)
	}
	return filepath.Join(d.Dir, ref), nil
}

func (d *Disk) Put(ctx context.Context, r io.Reader, size int64) (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	ref := hex.EncodeToString(id[:])
	p, _ := d.path(ref)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, io.LimitReader(r, size))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		os.Remove(p)
		return "", err
	}
	return ref, nil
}

func (d *Disk) ReadRange(ctx context.Context, ref string, blobSize, offset, length int64, w io.Writer) error {
	p, err := d.path(ref)
	if err != nil {
		return err
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, io.NewSectionReader(f, offset, length))
	return err
}

func (d *Disk) Delete(ctx context.Context, refs []string) error {
	for _, ref := range refs {
		p, err := d.path(ref)
		if err != nil {
			return err
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
