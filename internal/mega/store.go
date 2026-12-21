package mega

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"

	gomega "github.com/t3rm1n4l/go-mega"
)

const (
	// FolderName is the folder in each account's Cloud Drive that holds blobs
	// and metadata backups.
	FolderName = "MegaS3"
	// spare is left free on every account so that a quota reading a little
	// out of date does not send an upload into a full account.
	spare = 64 << 20
	// downloadTTL is how long a download handle (its URL) is reused.
	downloadTTL = 10 * time.Minute
)

// ErrNoSpace means no account has room for a blob.
var ErrNoSpace = errors.New("MEGA akkauntlarida bo'sh joy qolmadi: yana akkaunt qo'shing (megas3 account add <nom>)")

type Options struct {
	// Workers is how many 1 MiB pieces of one blob move at once.
	Workers int
	// MaxUploads is how many blobs upload at once over all accounts.
	MaxUploads int
	Logger     *slog.Logger
}

// Store is a blob.Store over several MEGA accounts. A blob goes to the
// account with the most free space; its ref names the account and the file.
type Store struct {
	opts     Options
	accounts map[string]*account
	names    []string // sorted
	// lost are accounts whose files can no longer be reached: MEGA blocked
	// them or their session is gone, or they were removed. Deleting a copy
	// there is skipped instead of failing for ever.
	lost    map[string]bool
	known   map[string]bool // every account Open was asked for
	uploads chan struct{}

	dlMu      sync.Mutex
	downloads map[string]cachedDownload
}

type account struct {
	name   string
	m      *gomega.Mega
	folder *gomega.Node

	mu       sync.Mutex
	total    int64
	used     int64
	reserved int64 // bytes of uploads in flight
	quotaAt  time.Time
	down     error // why no new files go here (blocked, session closed)
}

// accountDown is a failure after which an account takes no new files: MEGA
// blocked it or closed its session. Without this the emptiest account is a
// blocked one, and every upload would be sent to it and fail.
func accountDown(err error) bool {
	return errors.Is(err, gomega.EBLOCKED) || errors.Is(err, gomega.ESID)
}

// markDown stops new files going to a, logging only the first time.
func (s *Store) markDown(a *account, err error) {
	a.mu.Lock()
	first := a.down == nil
	if first {
		a.down = err
	}
	a.mu.Unlock()
	if first {
		s.opts.Logger.Error("MEGA account down: no new files go to it; files already in it cannot be read", "account", a.name, "err", err)
	}
}

type cachedDownload struct {
	d     *gomega.Download
	until time.Time
}

// ref is the JSON blob reference: the account and MEGA file handle the
// blob was uploaded to, and the copies made of it in other accounts.
type ref struct {
	Account string `json:"a"`
	Handle  string `json:"h"`
	Copies  []loc  `json:"c,omitempty"`
}

// loc is one copy of a blob.
type loc struct {
	Account string `json:"a"`
	Handle  string `json:"h"`
}

func (l loc) key() string { return l.Account + "/" + l.Handle }

func parseRef(raw string) (ref, error) {
	var rf ref
	if err := json.Unmarshal([]byte(raw), &rf); err != nil || rf.Handle == "" || rf.Account == "" {
		return ref{}, fmt.Errorf("invalid MEGA blob ref %q", raw)
	}
	return rf, nil
}

// locs lists every copy, the uploaded one first.
func (rf ref) locs() []loc {
	return append([]loc{{rf.Account, rf.Handle}}, rf.Copies...)
}

// Open resumes the stored sessions of the named accounts. An account that
// cannot sign in is left out and reported in failed, so the others keep
// serving; Open fails only when none is left.
func Open(ctx context.Context, dataDir string, names []string, opts Options) (s *Store, failed map[string]error, err error) {
	if len(names) == 0 {
		return nil, nil, errors.New("MEGA akkaunt yo'q: megas3 account add <nom>")
	}
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	if opts.MaxUploads <= 0 {
		opts.MaxUploads = 4
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	s = &Store{opts: opts, accounts: map[string]*account{}, uploads: make(chan struct{}, opts.MaxUploads), downloads: map[string]cachedDownload{}}
	failed = map[string]error{}
	s.lost, s.known = map[string]bool{}, map[string]bool{}
	for _, n := range names {
		s.known[n] = true
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	// MEGA answers empty bodies when hundreds of accounts sign in at once,
	// so only a few at a time.
	slots := make(chan struct{}, openParallel)
	for _, name := range names {
		wg.Go(func() {
			slots <- struct{}{}
			a, err := openAccountRetry(ctx, dataDir, name)
			<-slots
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed[name] = err
				if permanentOpenError(err) {
					s.lost[name] = true
				}
				return
			}
			s.accounts[name] = a
		})
	}
	wg.Wait()
	if len(s.accounts) == 0 {
		return nil, failed, fmt.Errorf("no MEGA account could sign in: %v", failed)
	}
	for name := range s.accounts {
		s.names = append(s.names, name)
	}
	sort.Strings(s.names)
	return s, failed, nil
}

// openParallel is how many accounts sign in at the same time.
const openParallel = 8

// openRetryDelays are the waits before signing an account in again after a
// failure that may pass (an empty or cut answer, a rate limit).
var openRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}

func openAccountRetry(ctx context.Context, dataDir, name string) (*account, error) {
	a, err := openAccount(ctx, dataDir, name)
	for _, d := range openRetryDelays {
		if err == nil || permanentOpenError(err) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(d):
		}
		a, err = openAccount(ctx, dataDir, name)
	}
	return a, err
}

// permanentOpenError is a failure no retry fixes: a blocked account, a
// closed session or a missing session file.
func permanentOpenError(err error) bool {
	return errors.Is(err, gomega.EBLOCKED) || errors.Is(err, gomega.ESID) ||
		errors.Is(err, errSessionClosed) || errors.Is(err, os.ErrNotExist)
}

var errSessionClosed = errors.New("sessiya tugagan yoki yopilgan")

func openAccount(ctx context.Context, dataDir, name string) (*account, error) {
	sess, err := LoadSession(dataDir, name)
	if err != nil {
		return nil, err
	}
	m := newClient()
	if err := m.LoginWithKeys(sess.SID, sess.Key); err != nil {
		if errors.Is(err, gomega.ESID) {
			return nil, fmt.Errorf("%w: megas3 account login %s", errSessionClosed, name)
		}
		return nil, err
	}
	folder, err := ensureFolder(m)
	if err != nil {
		return nil, err
	}
	a := &account{name: name, m: m, folder: folder}
	if err := a.refreshQuota(); err != nil {
		return nil, err
	}
	return a, ctx.Err()
}

func ensureFolder(m *gomega.Mega) (*gomega.Node, error) {
	root := m.FS.GetRoot()
	children, err := m.FS.GetChildren(root)
	if err != nil {
		return nil, err
	}
	for _, c := range children {
		if c.GetType() == gomega.FOLDER && c.GetName() == FolderName {
			return c, nil
		}
	}
	return m.CreateDir(FolderName, root)
}

func (a *account) refreshQuota() error {
	q, err := a.m.GetQuota()
	if err != nil {
		return fmt.Errorf("account %s: quota: %w", a.name, err)
	}
	a.mu.Lock()
	a.total, a.used, a.quotaAt = int64(q.Mstrg), int64(q.Cstrg), time.Now()
	a.mu.Unlock()
	return nil
}

func (a *account) isDown() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.down != nil
}

func (a *account) free() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down != nil {
		return -1
	}
	return a.total - a.used - a.reserved - spare
}

// Usage is one account's quota as MEGA last reported it.
type Usage struct {
	Name  string
	Total int64
	Used  int64
	At    time.Time
	Down  error // set once MEGA blocked the account or closed its session
}

// Usage reports every open account, sorted by name.
func (s *Store) Usage() []Usage {
	out := make([]Usage, 0, len(s.names))
	for _, name := range s.names {
		a := s.accounts[name]
		a.mu.Lock()
		out = append(out, Usage{Name: name, Total: a.total, Used: a.used, At: a.quotaAt, Down: a.down})
		a.mu.Unlock()
	}
	return out
}

// RefreshQuotas reads every account's quota again, so space freed or taken
// outside this server is seen.
func (s *Store) RefreshQuotas() error {
	var errs []error
	for _, name := range s.names {
		a := s.accounts[name]
		err := a.refreshQuota()
		if accountDown(err) {
			s.markDown(a, err)
			continue // logged once by markDown
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// pick reserves size bytes on the account with the most free space,
// leaving out the accounts in skip.
func (s *Store) pick(size int64, skip map[string]bool) (*account, error) {
	var best *account
	var bestFree int64
	for _, name := range s.names {
		a := s.accounts[name]
		if skip[name] {
			continue
		}
		if f := a.free(); f >= size && (best == nil || f > bestFree) {
			best, bestFree = a, f
		}
	}
	if best == nil {
		return nil, ErrNoSpace
	}
	best.mu.Lock()
	best.reserved += size
	best.mu.Unlock()
	return best, nil
}

func randomName(prefix, ext string) (string, error) {
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(id[:]) + ext, nil
}

func (s *Store) Put(ctx context.Context, r io.Reader, size int64) (string, error) {
	if size <= 0 {
		return "", fmt.Errorf("blob size %d out of range", size)
	}
	select {
	case s.uploads <- struct{}{}:
		defer func() { <-s.uploads }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	a, err := s.pick(size, nil)
	if err != nil {
		return "", err
	}
	name, err := randomName("blob-", ".bin")
	if err != nil {
		return "", err
	}
	node, err := s.upload(ctx, a, a.folder, name, r, size)
	a.mu.Lock()
	a.reserved -= size
	if err == nil {
		a.used += size
	}
	a.mu.Unlock()
	if accountDown(err) {
		s.markDown(a, err)
	}
	if errors.Is(err, gomega.EOVERQUOTA) || errors.Is(err, gomega.EGOINGOVERQUOTA) {
		if qerr := a.refreshQuota(); qerr != nil {
			s.opts.Logger.Warn("refresh quota", "err", qerr)
		}
	}
	if err != nil {
		return "", fmt.Errorf("account %s: %w", a.name, err)
	}
	b, err := json.Marshal(ref{Account: a.name, Handle: node.GetHash()})
	return string(b), err
}

// upload sends exactly size bytes of r as a new file, Workers pieces at a
// time. MEGA encrypts and authenticates each piece separately, so pieces may
// arrive in any order.
func (s *Store) upload(ctx context.Context, a *account, parent *gomega.Node, name string, r io.Reader, size int64) (*gomega.Node, error) {
	u, err := a.m.NewUpload(parent, name, size)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	type piece struct {
		id   int
		data []byte
	}
	work := make(chan piece)
	var wg sync.WaitGroup
	for range s.opts.Workers {
		wg.Go(func() {
			for p := range work {
				if ctx.Err() != nil {
					continue
				}
				if err := u.UploadChunk(p.id, p.data); err != nil {
					cancel(err)
				}
			}
		})
	}
	readErr := func() error {
		defer close(work)
		for id := range u.Chunks() {
			_, n, err := u.ChunkLocation(id)
			if err != nil {
				return err
			}
			data := make([]byte, n)
			if _, err := io.ReadFull(r, data); err != nil {
				return err
			}
			select {
			case work <- piece{id, data}:
			case <-ctx.Done():
				return nil
			}
		}
		return nil
	}()
	wg.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return u.Finish()
}

func (s *Store) nodeAt(l loc) (*account, *gomega.Node, error) {
	a, ok := s.accounts[l.Account]
	if !ok {
		return nil, nil, fmt.Errorf("blob copy is in account %s, which is not signed in", l.Account)
	}
	return a, a.m.FS.HashLookup(l.Handle), nil
}

func (s *Store) download(key string, a *account, n *gomega.Node) (*gomega.Download, error) {
	now := time.Now()
	s.dlMu.Lock()
	c, ok := s.downloads[key]
	s.dlMu.Unlock()
	if ok && now.Before(c.until) {
		return c.d, nil
	}
	d, err := a.m.NewDownload(n)
	if err != nil {
		return nil, err
	}
	s.dlMu.Lock()
	defer s.dlMu.Unlock()
	for k, v := range s.downloads {
		if now.After(v.until) {
			delete(s.downloads, k)
		}
	}
	s.downloads[key] = cachedDownload{d: d, until: now.Add(downloadTTL)}
	return d, nil
}

func (s *Store) forgetDownload(key string) {
	s.dlMu.Lock()
	delete(s.downloads, key)
	s.dlMu.Unlock()
}

func (s *Store) ReadRange(ctx context.Context, raw string, blobSize, offset, length int64, w io.Writer) error {
	if length <= 0 {
		return nil
	}
	rf, err := parseRef(raw)
	if err != nil {
		return err
	}
	// Copies hold the same bytes, so a read that fails on one goes on from
	// the next byte on another.
	cw := &countingWriter{w: w}
	var errs []error
	for _, l := range rf.locs() {
		err := s.readAt(ctx, l, offset+cw.n, length-cw.n, cw)
		if err == nil || ctx.Err() != nil || cw.err != nil {
			return err
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Store) readAt(ctx context.Context, l loc, offset, length int64, w io.Writer) error {
	a, n, err := s.nodeAt(l)
	if err != nil {
		return err
	}
	if n == nil {
		return fmt.Errorf("account %s: blob file %s is gone from MEGA", a.name, l.Handle)
	}
	err = readFresh(ctx, func(fresh bool) (pieceSource, error) {
		if fresh {
			s.forgetDownload(l.key())
		}
		return s.download(l.key(), a, n)
	}, offset, length, s.opts.Workers, w)
	if err != nil && ctx.Err() == nil {
		s.forgetDownload(l.key())
		return fmt.Errorf("account %s: %w", a.name, err)
	}
	return err
}

// downloadAttempts is how many download URLs one read may go through.
const downloadAttempts = 3

// readFresh reads a range, and when MEGA refuses a download URL (they expire
// sooner than the cache keeps them) asks open for a fresh one and goes on
// from the first byte not yet written.
func readFresh(ctx context.Context, open func(fresh bool) (pieceSource, error), offset, length int64, workers int, w io.Writer) error {
	cw := &countingWriter{w: w}
	var err error
	for attempt := range downloadAttempts {
		var d pieceSource
		d, err = open(attempt > 0)
		if err != nil {
			continue
		}
		err = readPieces(ctx, d, offset+cw.n, length-cw.n, workers, cw)
		if err == nil || ctx.Err() != nil || cw.err != nil {
			return err // done, or the client is gone
		}
	}
	return err
}

type countingWriter struct {
	w   io.Writer
	n   int64
	err error
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	if err != nil {
		c.err = err
	}
	return n, err
}

// pieceSource is the part of a MEGA download readPieces needs.
type pieceSource interface {
	Chunks() int
	ChunkLocation(id int) (position int64, size int, err error)
	DownloadChunk(id int) ([]byte, error)
}

// readPieces writes bytes [offset, offset+length) of the file, fetching up
// to workers pieces ahead while writing them in order.
func readPieces(ctx context.Context, d pieceSource, offset, length int64, workers int, w io.Writer) error {
	first, err := pieceAt(d, offset)
	if err != nil {
		return err
	}
	last, err := pieceAt(d, offset+length-1)
	if err != nil {
		return err
	}
	type result struct {
		data []byte
		err  error
	}
	var pending []chan result
	next := first
	for id := first; id <= last; id++ {
		for ; next <= last && next < id+workers; next++ {
			ch := make(chan result, 1)
			pending = append(pending, ch)
			go func(id int) {
				data, err := d.DownloadChunk(id)
				ch <- result{data, err}
			}(next)
		}
		var res result
		select {
		case res = <-pending[0]:
		case <-ctx.Done():
			return ctx.Err()
		}
		pending = pending[1:]
		if res.err != nil {
			return res.err
		}
		pos, _, err := d.ChunkLocation(id)
		if err != nil {
			return err
		}
		lo := max(offset-pos, 0)
		hi := min(offset+length-pos, int64(len(res.data)))
		if _, err := w.Write(res.data[lo:hi]); err != nil {
			return err
		}
	}
	return nil
}

// pieceAt finds the piece holding byte pos.
func pieceAt(d pieceSource, pos int64) (int, error) {
	n := d.Chunks()
	var err error
	i := sort.Search(n, func(i int) bool {
		start, size, e := d.ChunkLocation(i)
		if e != nil {
			err = e
		}
		return start+int64(size) > pos
	})
	if err != nil {
		return 0, err
	}
	if i == n {
		return 0, fmt.Errorf("offset %d is past the end of the file", pos)
	}
	return i, nil
}

// Delete removes what it can and reports the rest, so one account that is
// not signed in does not keep the others' garbage.
func (s *Store) Delete(ctx context.Context, refs []string) error {
	var errs []error
	for _, raw := range refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		rf, err := parseRef(raw)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, s.deleteLocs(rf.locs()))
	}
	return errors.Join(errs...)
}

// deleteLocs removes copies. A copy in an account MEGA blocked cannot be
// removed and is no longer counted, so it is skipped rather than kept as a
// failure that would hold the blob forever.
func (s *Store) deleteLocs(locs []loc) error {
	var errs []error
	for _, l := range locs {
		if s.lost[l.Account] || !s.known[l.Account] {
			continue
		}
		a, n, err := s.nodeAt(l)
		if err != nil {
			errs = append(errs, err) // signs in again later: retried then
			continue
		}
		s.forgetDownload(l.key())
		if n == nil || a.isDown() {
			continue
		}
		size := n.GetSize()
		if err := a.m.Delete(n, true); err != nil && !errors.Is(err, gomega.ENOENT) {
			if accountDown(err) {
				s.markDown(a, err)
				continue
			}
			errs = append(errs, fmt.Errorf("account %s: %w", a.name, err))
			continue
		}
		a.mu.Lock()
		a.used = max(a.used-size, 0)
		a.mu.Unlock()
	}
	return errors.Join(errs...)
}
