package mega

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	gomega "github.com/t3rm1n4l/go-mega"
)

// ErrNoCopyLeft is a blob all of whose copies are in accounts that are
// blocked or not signed in: nothing can be read or copied from.
var ErrNoCopyLeft = errors.New("no readable copy of the blob is left")

// Healthy counts the copies of a blob that can be read now: in an account
// that is signed in and not blocked.
func (s *Store) Healthy(raw string) (int, error) {
	rf, err := parseRef(raw)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, l := range rf.locs() {
		if a, ok := s.accounts[l.Account]; ok && !a.isDown() {
			n++
		}
	}
	return n, nil
}

// Replicate copies a blob into other accounts until want copies can be
// read, and returns the new ref. The copies are made on MEGA's side (a
// public link imported into the other account, then closed), so no bytes
// pass through this server. Each copy goes to the emptiest account that
// holds none yet; a copy in a blocked account is kept in the ref but not
// counted. When fewer copies could be made, the ref still carries the ones
// that were, along with the error.
func (s *Store) Replicate(ctx context.Context, raw string, size int64, want int) (string, error) {
	rf, err := parseRef(raw)
	if err != nil {
		return raw, err
	}
	holds := map[string]bool{}
	var source *account
	var sourceNode *gomega.Node
	healthy := 0
	for _, l := range rf.locs() {
		holds[l.Account] = true
		a, n, err := s.nodeAt(l)
		if err != nil || n == nil || a.isDown() {
			continue
		}
		healthy++
		if source == nil {
			source, sourceNode = a, n
		}
	}
	if healthy >= want {
		return raw, nil
	}
	if source == nil {
		return raw, ErrNoCopyLeft
	}

	handle, key, err := source.exportFile(sourceNode)
	if err != nil {
		return raw, s.accountErr(source, fmt.Errorf("public link: %w", err))
	}
	defer func() {
		// A link left open would let anyone with it read the blob's bytes
		// (encrypted, but still); a fresh context so a stop does not skip it.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := source.unexport(cctx, sourceNode.GetHash()); err != nil {
			s.opts.Logger.Warn("close MEGA public link", "account", source.name, "err", err)
		}
	}()

	var errs []error
	for healthy < want {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		target, err := s.pick(size, holds)
		if err != nil {
			errs = append(errs, err)
			break
		}
		holds[target.name] = true
		h, err := target.importFile(ctx, handle, key, sourceNode.GetName())
		target.mu.Lock()
		target.reserved -= size
		if err == nil {
			target.used += size
		}
		target.mu.Unlock()
		if err != nil {
			errs = append(errs, s.accountErr(target, fmt.Errorf("copy into account %s: %w", target.name, err)))
			continue // the next emptiest account may take it
		}
		rf.Copies = append(rf.Copies, loc{target.name, h})
		healthy++
	}
	b, err := json.Marshal(rf)
	if err != nil {
		return raw, err
	}
	return string(b), errors.Join(errs...)
}

// accountErr marks the account down when err says MEGA blocked it.
func (s *Store) accountErr(a *account, err error) error {
	if accountDown(err) {
		s.markDown(a, err)
	}
	return err
}

// DropAdded removes the copies newRaw has and oldRaw has not: the work of a
// Replicate whose result could not be saved.
func (s *Store) DropAdded(oldRaw, newRaw string) error {
	old, err := parseRef(oldRaw)
	if err != nil {
		return err
	}
	cur, err := parseRef(newRaw)
	if err != nil {
		return err
	}
	return s.deleteLocs(slices.DeleteFunc(cur.locs(), func(l loc) bool { return slices.Contains(old.locs(), l) }))
}
