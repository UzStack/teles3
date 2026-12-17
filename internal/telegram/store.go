package telegram

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/gotd/td/telegram/downloader/fileref"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"

	"teles3/internal/meta"
)

const (
	// partAlign is the downloader part size; window offsets must be multiples of it.
	partAlign = 512 << 10
	// windowSize is how much one download stream fetches. Windows of a read are
	// spread over the accounts and written to the client in order.
	windowSize = 4 << 20
	// MaxBlobSize is the largest document a regular account can upload (4000 parts of 512 KiB).
	MaxBlobSize = 4000 * (512 << 10)
	maxLocCache = 100_000
)

// Member is one account's access to one channel.
type Member struct {
	Account *Account
	Channel Channel
}

// Backup is an account that keeps a copy of every blob in its own channel.
type Backup struct {
	Name    string
	Storage Member // its view of the storage channel, the source of copies
	Replica Member // its own channel
}

// ref is the blob reference kept in the metadata store. File fields are a
// cache valid only for the account that uploaded the blob (empty Account
// means the primary) and may be empty.
type ref struct {
	MsgID      int    `json:"m"`
	Account    string `json:"a,omitempty"`
	DocID      int64  `json:"i,omitempty"` // document, or photo when PhotoSize is set
	AccessHash int64  `json:"h,omitempty"`
	FileRef    []byte `json:"r,omitempty"`
	PhotoSize  string `json:"p,omitempty"`  // size type of a photo posted to the channel
	Imported   bool   `json:"in,omitempty"` // posted to the channel by hand, not uploaded by us
}

// location is where the file of the ref is, from the account that cached it.
func (r ref) location() tg.InputFileLocationClass {
	if r.PhotoSize != "" {
		return &tg.InputPhotoFileLocation{ID: r.DocID, AccessHash: r.AccessHash, FileReference: r.FileRef, ThumbSize: r.PhotoSize}
	}
	return &tg.InputDocumentFileLocation{ID: r.DocID, AccessHash: r.AccessHash, FileReference: r.FileRef}
}

type StoreOptions struct {
	UploadThreads   int // parts of one upload in flight; 0 keeps the library default
	DownloadWindows int // windows of one read in flight, over all accounts
	MaxUploads      int // uploads running at once per uploading account
	// BackupReads lets backup accounts share every read. Off, their copies
	// are only tried when the storage channel cannot serve a window.
	BackupReads bool
	Logger      *slog.Logger
}

// Store is a blob.Store over the storage channel: the primary and helper
// accounts upload and download, backups hold copies.
type Store struct {
	primary Member
	readers []Member // also the uploaders: Telegram caps each account's upload speed
	backups []Backup
	meta    *meta.Store
	opts    StoreOptions
	uploads chan struct{}
	wake    []chan struct{} // one per backup, nudged after uploads
	log     *slog.Logger

	mu   sync.Mutex
	locs map[locKey]tg.InputFileLocationClass
	busy []int // uploads running per reader
}

type locKey struct {
	account string
	channel int64
	msg     int
}

// source is one place a blob can be read from.
type source struct {
	member Member
	msg    int
}

func NewStore(primary Member, helpers []Member, backups []Backup, m *meta.Store, opts StoreOptions) *Store {
	readers := append([]Member{primary}, helpers...)
	if opts.DownloadWindows <= 0 {
		// Measured: more windows per account keep its share of a read flowing
		// while a slower account holds one up; past ~24 it got slower again.
		opts.DownloadWindows = min(12*(len(readers)+len(backups)), 24)
	}
	if opts.MaxUploads <= 0 {
		opts.MaxUploads = 4
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	s := &Store{
		primary: primary,
		readers: readers,
		backups: backups,
		meta:    m,
		opts:    opts,
		uploads: make(chan struct{}, opts.MaxUploads*len(readers)),
		busy:    make([]int, len(readers)),
		log:     opts.Logger,
		locs:    map[locKey]tg.InputFileLocationClass{},
	}
	for range backups {
		s.wake = append(s.wake, make(chan struct{}, 1))
	}
	return s
}

func randomInt64() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return int64(binary.LittleEndian.Uint64(b[:]))
}

func (s *Store) Put(ctx context.Context, r io.Reader, size int64) (string, error) {
	if size <= 0 || size > MaxBlobSize {
		return "", fmt.Errorf("blob size %d out of range", size)
	}
	select {
	case s.uploads <- struct{}{}:
		defer func() { <-s.uploads }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	i := s.acquireUploader()
	defer s.releaseUploader(i)
	up := s.readers[i]
	msg, doc, err := s.sendFile(ctx, up, "blob-"+hex.EncodeToString(id[:])+".bin", r, size)
	if err != nil {
		return "", fmt.Errorf("account %s: %w", up.Account.Name, err)
	}
	if doc.Size != size {
		s.deleteQuietly(s.primary, msg.ID)
		return "", fmt.Errorf("telegram stored %d bytes, expected %d", doc.Size, size)
	}
	owner := ""
	if up.Account != s.primary.Account {
		owner = up.Account.Name
	}
	b, err := json.Marshal(ref{MsgID: msg.ID, Account: owner, DocID: doc.ID, AccessHash: doc.AccessHash, FileRef: doc.FileReference})
	if err != nil {
		return "", err
	}
	s.wakeReplicators()
	return string(b), nil
}

// wakeReplicators tells backups a new blob is waiting to be copied.
func (s *Store) wakeReplicators() {
	for _, w := range s.wake {
		select {
		case w <- struct{}{}:
		default:
		}
	}
}

// acquireUploader picks the account with the fewest uploads running.
func (s *Store) acquireUploader() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	best := 0
	for i, n := range s.busy {
		if n < s.busy[best] {
			best = i
		}
	}
	s.busy[best]++
	return best
}

func (s *Store) releaseUploader(i int) {
	s.mu.Lock()
	s.busy[i]--
	s.mu.Unlock()
}

// sendFile uploads r through the member's account as a document message of
// the storage channel.
func (s *Store) sendFile(ctx context.Context, m Member, name string, r io.Reader, size int64) (*tg.Message, *tg.Document, error) {
	up := m.Account.Client.Uploader()
	if s.opts.UploadThreads > 0 {
		up = up.WithThreads(s.opts.UploadThreads)
	}
	file, err := up.Upload(ctx, uploader.NewUpload(name, r, size))
	if err != nil {
		return nil, nil, fmt.Errorf("upload: %w", err)
	}
	updates, err := m.Account.API.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
		Silent: true,
		Peer:   m.Channel.peer(),
		Media: &tg.InputMediaUploadedDocument{
			ForceFile:  true,
			File:       file,
			MimeType:   "application/octet-stream",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}},
		},
		RandomID: randomInt64(),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("send document: %w", err)
	}
	msg, err := sentMessage(updates)
	if err != nil {
		return nil, nil, err
	}
	doc, err := messageDocument(msg)
	if err != nil {
		s.deleteQuietly(s.primary, msg.ID)
		return nil, nil, err
	}
	return msg, doc, nil
}

func sentMessage(updates tg.UpdatesClass) (*tg.Message, error) {
	for _, u := range updateList(updates) {
		if m, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if msg, ok := m.Message.(*tg.Message); ok {
				return msg, nil
			}
		}
	}
	return nil, errors.New("sent message not found in updates")
}

func updateList(updates tg.UpdatesClass) []tg.UpdateClass {
	switch u := updates.(type) {
	case *tg.Updates:
		return u.Updates
	case *tg.UpdatesCombined:
		return u.Updates
	}
	return nil
}

func (s *Store) deleteQuietly(m Member, msgID int) {
	if err := deleteMessages(context.Background(), m, []int{msgID}); err != nil {
		s.log.Warn("delete message", "account", m.Account.Name, "msg", msgID, "err", err)
	}
}

// sources lists the accounts that can serve the blob: active ones share the
// reads, fallbacks are tried only when every active one failed. The storage
// channel's members are active; copies in backup channels are fallbacks,
// unless BackupReads makes backup accounts' copies active.
func (s *Store) sources(ctx context.Context, r ref) (active, fallback []source) {
	for _, m := range s.readers {
		active = append(active, source{member: m, msg: r.MsgID})
	}
	if len(s.backups) == 0 {
		return active, nil
	}
	replicas, err := s.meta.Replicas(ctx, r.MsgID)
	if err != nil {
		s.log.Warn("look up replicas", "msg", r.MsgID, "err", err)
		return active, nil
	}
	for _, b := range s.backups {
		id, ok := replicas[b.Name]
		if !ok {
			continue
		}
		src := source{member: b.Replica, msg: id}
		if s.opts.BackupReads && !s.isReader(b.Name) {
			active = append(active, src)
		} else {
			fallback = append(fallback, src)
		}
	}
	return active, fallback
}

func (s *Store) isReader(account string) bool {
	for _, m := range s.readers {
		if m.Account.Name == account {
			return true
		}
	}
	return false
}

func (s *Store) key(src source) locKey {
	return locKey{account: src.member.Account.Name, channel: src.member.Channel.ID, msg: src.msg}
}

func (s *Store) remember(src source, loc tg.InputFileLocationClass) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.locs) >= maxLocCache {
		clear(s.locs)
	}
	s.locs[s.key(src)] = loc
}

// location finds the file of src as its account sees it.
func (s *Store) location(ctx context.Context, src source, r ref) (tg.InputFileLocationClass, error) {
	s.mu.Lock()
	loc, ok := s.locs[s.key(src)]
	s.mu.Unlock()
	if ok {
		return loc, nil
	}
	if src.msg == r.MsgID && r.DocID != 0 && s.uploadedBy(src, r) {
		loc = r.location()
	} else {
		msg, err := getMessage(ctx, src.member.Account.API, src.member.Channel, src.msg)
		if err != nil {
			return nil, err
		}
		file, err := messageFile(msg, r.PhotoSize)
		if err != nil {
			return nil, err
		}
		loc = file.location()
	}
	s.remember(src, loc)
	return loc, nil
}

func (s *Store) uploadedBy(src source, r ref) bool {
	if r.Account == "" {
		return src.member.Account == s.primary.Account
	}
	return src.member.Account.Name == r.Account
}

// refresher fetches the message again on an expired file reference.
func (s *Store) refresher(src source, loc tg.InputFileLocationClass) func(context.Context) (tg.InputFileLocationClass, error) {
	base := fileref.Message(src.member.Account.API, src.member.Channel.peer(), src.msg, loc)
	return func(ctx context.Context) (tg.InputFileLocationClass, error) {
		fresh, err := base(ctx)
		if err != nil {
			return nil, err
		}
		s.remember(src, fresh)
		return fresh, nil
	}
}

type window struct {
	data []byte
	err  error
}

// ReadRange streams [offset, offset+length) of a blob. Its 4 MiB windows are
// fetched concurrently, each from the next account in turn, and written to w
// in order as they arrive: nothing is staged on disk.
func (s *Store) ReadRange(ctx context.Context, rawRef string, blobSize, offset, length int64, w io.Writer) error {
	var r ref
	if err := json.Unmarshal([]byte(rawRef), &r); err != nil {
		return fmt.Errorf("bad telegram blob ref: %w", err)
	}
	srcs, fallback := s.sources(ctx, r)
	slots := sourceSlots(len(srcs), s.opts.DownloadWindows)
	return streamWindows(ctx, offset, length, s.opts.DownloadWindows, w, func(ctx context.Context, _ int, ws, n int64) ([]byte, error) {
		var first int
		select {
		case first = <-slots:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { slots <- first }()
		return s.fetchWindow(ctx, srcs, fallback, first, r, blobSize, ws, n)
	})
}

// sourceSlots hands out sources to windows: each source gets an equal share
// of the windows in flight and takes the next window as soon as it finishes
// one, so a fast account serves more of the read than a slow one.
func sourceSlots(sources, inFlight int) chan int {
	per := max(1, (inFlight+sources-1)/sources)
	slots := make(chan int, sources*per)
	for range per {
		for i := range sources {
			slots <- i
		}
	}
	return slots
}

type fetchFunc func(ctx context.Context, turn int, offset, n int64) ([]byte, error)

// streamWindows splits a range into part-aligned windows, keeps up to
// inFlight of them downloading and writes them to w in order.
func streamWindows(ctx context.Context, offset, length int64, inFlight int, w io.Writer, fetch fetchFunc) error {
	if length <= 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	start := offset - offset%partAlign
	end := offset + length
	pending := make(chan chan window, max(inFlight-1, 0))
	go func() {
		defer close(pending)
		turn := 0
		for ws := start; ws < end; ws += windowSize {
			result := make(chan window, 1)
			select {
			case pending <- result:
			case <-ctx.Done():
				return
			}
			go func(turn int, ws, n int64) {
				data, err := fetch(ctx, turn, ws, n)
				result <- window{data, err}
			}(turn, ws, min(windowSize, end-ws))
			turn++
		}
	}()

	skip := offset - start
	for result := range pending {
		var win window
		select {
		case win = <-result:
		case <-ctx.Done():
			return ctx.Err()
		}
		if win.err != nil {
			return win.err
		}
		if _, err := w.Write(win.data[skip:]); err != nil {
			return err
		}
		skip = 0
	}
	return ctx.Err()
}

// fetchWindow tries the sources starting from the given one, moving on when
// one fails.
func (s *Store) fetchWindow(ctx context.Context, srcs, fallback []source, turn int, r ref, blobSize, offset, n int64) ([]byte, error) {
	var errs []error
	order := make([]source, 0, len(srcs)+len(fallback))
	for _, i := range sourceOrder(len(srcs), turn) {
		order = append(order, srcs[i])
	}
	for _, src := range append(order, fallback...) {
		data, err := s.fetchFrom(ctx, src, r, blobSize, offset, n)
		if err == nil {
			return data, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s.log.Warn("window download failed, trying next account", "account", src.member.Account.Name, "msg", src.msg, "offset", offset, "err", err)
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

// sourceOrder is the order sources are tried for a window: the assigned one
// first, then the others.
func sourceOrder(n, turn int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = (turn + i) % n
	}
	return out
}

var errWindowFull = errors.New("window full")

// limitBuffer collects up to n bytes and then stops the download.
type limitBuffer struct {
	buf bytes.Buffer
	n   int64
}

func (l *limitBuffer) Write(p []byte) (int, error) {
	room := l.n - int64(l.buf.Len())
	if int64(len(p)) >= room {
		l.buf.Write(p[:room])
		return int(room), errWindowFull
	}
	return l.buf.Write(p)
}

func (s *Store) fetchFrom(ctx context.Context, src source, r ref, blobSize, offset, n int64) ([]byte, error) {
	loc, err := s.location(ctx, src, r)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	lb := &limitBuffer{n: n}
	lb.buf.Grow(int(n))
	_, err = src.member.Account.Client.Download(loc).
		WithSize(blobSize).
		WithOffset(offset).
		WithRefresh(s.refresher(src, loc)).
		Stream(ctx, lb)
	if err != nil && !errors.Is(err, errWindowFull) {
		return nil, fmt.Errorf("download msg %d at %d via %s: %w", src.msg, offset, src.member.Account.Name, err)
	}
	if int64(lb.buf.Len()) != n {
		return nil, fmt.Errorf("download msg %d at %d via %s: got %d bytes, want %d", src.msg, offset, src.member.Account.Name, lb.buf.Len(), n)
	}
	s.log.Debug("window downloaded", "account", src.member.Account.Name, "msg", src.msg, "bytes", n, "ms", time.Since(start).Milliseconds())
	return lb.buf.Bytes(), nil
}

// Delete removes blob messages and every backup copy of them.
func (s *Store) Delete(ctx context.Context, refs []string) error {
	ids := make([]int, 0, len(refs))
	for _, raw := range refs {
		var r ref
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return fmt.Errorf("bad telegram blob ref: %w", err)
		}
		ids = append(ids, r.MsgID)
	}
	for _, b := range s.backups {
		var copies []int
		for _, id := range ids {
			replicas, err := s.meta.Replicas(ctx, id)
			if err != nil {
				return err
			}
			if m, ok := replicas[b.Name]; ok {
				copies = append(copies, m)
			}
		}
		if err := deleteMessages(ctx, b.Replica, copies); err != nil {
			return fmt.Errorf("backup %s: %w", b.Name, err)
		}
		if err := s.meta.DeleteReplicas(ctx, b.Name, copies); err != nil {
			return err
		}
	}
	return deleteMessages(ctx, s.primary, ids)
}

func deleteMessages(ctx context.Context, m Member, ids []int) error {
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 100)]
		ids = ids[len(batch):]
		if _, err := m.Account.API.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{Channel: m.Channel.input(), ID: batch}); err != nil {
			return fmt.Errorf("delete messages: %w", err)
		}
	}
	return nil
}
