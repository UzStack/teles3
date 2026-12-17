package telegram

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"teles3/internal/meta"
)

const (
	inboxPoll    = 5 * time.Second
	inboxPtsKey  = "inbox_pts"
	inboxBatch   = 100
	captionMeta  = "x-amz-meta-caption"
	messageMeta  = "x-amz-meta-telegram-message"
	photoType    = "image/jpeg"
	fallbackType = "application/octet-stream"
)

// InboxOptions says what to do with messages people post to the storage channel.
type InboxOptions struct {
	// Bucket receives every file posted or forwarded to the channel; empty
	// leaves posted files alone.
	Bucket string
	// Describe answers a "stat" reply to a message: what S3 objects hold its
	// file. Nil turns the command off.
	Describe func(ctx context.Context, msgID int) (string, error)
}

// RunInbox watches the storage channel. With a bucket, every file posted by
// hand, or forwarded, becomes an object. Nothing is downloaded or uploaded
// again: the object points at the message, as uploaded blobs do. Deleting the
// message deletes the object, and deleting the object deletes the message.
func (s *Store) RunInbox(ctx context.Context, opts InboxOptions) {
	go func() {
		for {
			if err := s.inboxOnce(ctx, opts); err != nil && ctx.Err() == nil {
				s.log.Error("channel inbox", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(inboxPoll):
			}
		}
	}()
}

// inboxOnce applies the channel changes since the saved position. Asking for
// the difference, rather than listening to pushed updates, also catches what
// was posted while the server was down.
func (s *Store) inboxOnce(ctx context.Context, opts InboxOptions) error {
	pts, err := s.inboxPts(ctx)
	if err != nil {
		return err
	}
	api := s.primary.Account.API
	for {
		diff, err := api.UpdatesGetChannelDifference(ctx, &tg.UpdatesGetChannelDifferenceRequest{
			Channel: s.primary.Channel.input(),
			Filter:  &tg.ChannelMessagesFilterEmpty{},
			Pts:     pts,
			Limit:   inboxBatch,
		})
		if tgerr.Is(err, "PERSISTENT_TIMESTAMP_INVALID") {
			s.log.Warn("channel inbox position is invalid, starting from now")
			return s.meta.DeleteSetting(ctx, inboxPtsKey)
		}
		if err != nil {
			return fmt.Errorf("channel difference: %w", err)
		}
		final := true
		switch d := diff.(type) {
		case *tg.UpdatesChannelDifferenceEmpty:
			pts = d.Pts
		case *tg.UpdatesChannelDifference:
			if err := s.applyInbox(ctx, opts, d.NewMessages, d.OtherUpdates); err != nil {
				return err
			}
			pts, final = d.Pts, d.Final
		case *tg.UpdatesChannelDifferenceTooLong:
			// Telegram only returns the latest messages here: deletions in the gap are lost.
			s.log.Warn("channel inbox fell too far behind; importing only the latest messages")
			if err := s.applyInbox(ctx, opts, d.Messages, nil); err != nil {
				return err
			}
			dialog, ok := d.Dialog.(*tg.Dialog)
			if !ok {
				return fmt.Errorf("unexpected dialog %T", d.Dialog)
			}
			pts = dialog.Pts
		default:
			return fmt.Errorf("unexpected difference %T", diff)
		}
		if err := s.meta.SetSetting(ctx, inboxPtsKey, strconv.Itoa(pts)); err != nil {
			return err
		}
		if final {
			return nil
		}
	}
}

// inboxPts is the saved channel position. The first run starts from now:
// earlier messages are the gateway's own blobs and backups.
func (s *Store) inboxPts(ctx context.Context) (int, error) {
	v, err := s.meta.Setting(ctx, inboxPtsKey)
	if err == nil {
		return strconv.Atoi(v)
	}
	if !errors.Is(err, meta.ErrNotFound) {
		return 0, err
	}
	full, err := s.primary.Account.API.ChannelsGetFullChannel(ctx, s.primary.Channel.input())
	if err != nil {
		return 0, fmt.Errorf("get channel: %w", err)
	}
	ch, ok := full.FullChat.(*tg.ChannelFull)
	if !ok {
		return 0, fmt.Errorf("unexpected full chat %T", full.FullChat)
	}
	return ch.Pts, s.meta.SetSetting(ctx, inboxPtsKey, strconv.Itoa(ch.Pts))
}

func (s *Store) applyInbox(ctx context.Context, opts InboxOptions, msgs []tg.MessageClass, updates []tg.UpdateClass) error {
	for _, m := range msgs {
		msg, ok := m.(*tg.Message)
		if !ok {
			continue
		}
		if target, ok := statTarget(msg); ok && opts.Describe != nil {
			s.answerStat(ctx, opts.Describe, msg.ID, target)
			continue
		}
		if opts.Bucket == "" {
			continue
		}
		if err := s.importMessage(ctx, opts.Bucket, msg); err != nil {
			return fmt.Errorf("import message %d: %w", msg.ID, err)
		}
	}
	for _, u := range updates {
		del, ok := u.(*tg.UpdateDeleteChannelMessages)
		if !ok || del.ChannelID != s.primary.Channel.ID {
			continue
		}
		names, err := s.meta.DeleteImported(ctx, del.Messages)
		if err != nil {
			return err
		}
		for _, n := range names {
			s.log.Info("channel file deleted, object removed", "object", n)
		}
	}
	return nil
}

func (s *Store) importMessage(ctx context.Context, bucket string, msg *tg.Message) error {
	file, ok := postedFile(msg)
	if !ok {
		return nil
	}
	done, err := s.meta.HasImport(ctx, msg.ID)
	if err != nil || done {
		return err
	}
	raw, err := json.Marshal(file.ref)
	if err != nil {
		return err
	}
	headers := map[string]string{"Content-Type": file.contentType, messageMeta: strconv.Itoa(msg.ID)}
	if msg.Message != "" {
		// Header values must be ASCII on one line; percent-encoding keeps any
		// caption intact and decodes with decodeURIComponent / urllib.parse.unquote.
		headers[captionMeta] = url.PathEscape(msg.Message)
	}
	sum := md5.Sum([]byte("telegram:" + strconv.FormatInt(file.ref.DocID, 10)))
	obj, err := s.meta.ImportObject(ctx, meta.Object{
		Bucket:     bucket,
		Size:       file.size,
		ETag:       hex.EncodeToString(sum[:]),
		Headers:    headers,
		Tags:       map[string]string{},
		ModifiedAt: time.Unix(int64(msg.Date), 0),
	}, string(raw), numberedKeys(file.name))
	if err != nil {
		return err
	}
	s.log.Info("channel file imported", "object", obj.Bucket+"/"+obj.Key, "bytes", obj.Size, "msg", msg.ID)
	s.wakeReplicators()
	return nil
}

type posted struct {
	ref         ref
	name        string
	contentType string
	size        int64
}

// postedFile is the file a message carries, if it is one a person posted:
// the gateway's own blob and metadata backup messages are skipped.
func postedFile(msg *tg.Message) (posted, bool) {
	switch media := msg.Media.(type) {
	case *tg.MessageMediaDocument:
		doc, ok := media.Document.(*tg.Document)
		if !ok || doc.Size <= 0 {
			return posted{}, false
		}
		name := documentName(doc)
		if isOwnFile(name) {
			return posted{}, false
		}
		if name == "" {
			name = "file_" + strconv.Itoa(msg.ID) + extension(doc.MimeType)
		}
		ct := doc.MimeType
		if ct == "" {
			ct = fallbackType
		}
		return posted{
			ref:  ref{MsgID: msg.ID, DocID: doc.ID, AccessHash: doc.AccessHash, FileRef: doc.FileReference, Imported: true},
			name: name, contentType: ct, size: doc.Size,
		}, true
	case *tg.MessageMediaPhoto:
		photo, ok := media.Photo.(*tg.Photo)
		if !ok {
			return posted{}, false
		}
		size, kind := largestPhotoSize(photo)
		if size <= 0 {
			return posted{}, false
		}
		return posted{
			ref:  ref{MsgID: msg.ID, DocID: photo.ID, AccessHash: photo.AccessHash, FileRef: photo.FileReference, PhotoSize: kind, Imported: true},
			name: "photo_" + strconv.Itoa(msg.ID) + ".jpg", contentType: photoType, size: int64(size),
		}, true
	}
	return posted{}, false
}

func documentName(doc *tg.Document) string {
	for _, a := range doc.Attributes {
		if f, ok := a.(*tg.DocumentAttributeFilename); ok {
			// A key segment, not a path: a slash would invent folders.
			return strings.ReplaceAll(strings.TrimSpace(f.FileName), "/", "_")
		}
	}
	return ""
}

// isOwnFile matches the names the gateway gives its own messages.
func isOwnFile(name string) bool {
	return (strings.HasPrefix(name, "blob-") && strings.HasSuffix(name, ".bin")) ||
		(strings.HasPrefix(name, "teles3-meta-") && strings.HasSuffix(name, ".db"))
}

func extension(contentType string) string {
	exts, err := mime.ExtensionsByType(contentType)
	if err != nil || len(exts) == 0 {
		return ""
	}
	return exts[0]
}

// largestPhotoSize picks the full-size version of a photo.
func largestPhotoSize(p *tg.Photo) (size int, kind string) {
	for _, s := range p.Sizes {
		switch v := s.(type) {
		case *tg.PhotoSize:
			if v.Size > size {
				size, kind = v.Size, v.Type
			}
		case *tg.PhotoSizeProgressive:
			if n := len(v.Sizes); n > 0 && v.Sizes[n-1] > size {
				size, kind = v.Sizes[n-1], v.Type
			}
		}
	}
	return size, kind
}

// numberedKeys names copies like a file manager: "a.mp4", "a (2).mp4", ...
func numberedKeys(name string) func(int) string {
	ext := path.Ext(name)
	base := strings.TrimSuffix(name, ext)
	return func(n int) string {
		if n == 1 {
			return name
		}
		return fmt.Sprintf("%s (%d)%s", base, n, ext)
	}
}

// statTarget is the message a "stat" reply asks about.
func statTarget(msg *tg.Message) (int, bool) {
	if msg.Media != nil {
		return 0, false
	}
	cmd := strings.ToLower(strings.TrimSpace(msg.Message))
	if cmd != "stat" && cmd != "/stat" {
		return 0, false
	}
	reply, ok := msg.ReplyTo.(*tg.MessageReplyHeader)
	if !ok || reply.ReplyToMsgID == 0 {
		return 0, false
	}
	return reply.ReplyToMsgID, true
}

// maxMessageLen is Telegram's limit on a text message.
const maxMessageLen = 4096

// answerStat replies to the command. A failure is only logged: a lost answer
// must not stop the channel position from moving on.
func (s *Store) answerStat(ctx context.Context, describe func(context.Context, int) (string, error), cmdID, target int) {
	text, err := describe(ctx, target)
	if err != nil {
		s.log.Error("describe message", "msg", target, "err", err)
		text = "Ma'lumotni olib bo'lmadi: " + err.Error()
	}
	if r := []rune(text); len(r) > maxMessageLen {
		text = string(r[:maxMessageLen-1]) + "…"
	}
	_, err = s.primary.Account.API.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
		Silent:    true,
		NoWebpage: true,
		Peer:      s.primary.Channel.peer(),
		ReplyTo:   &tg.InputReplyToMessage{ReplyToMsgID: cmdID},
		Message:   text,
		RandomID:  randomInt64(),
	})
	if err != nil {
		s.log.Error("answer stat", "msg", target, "err", err)
	}
}
