package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gotd/td/tg"
)

const (
	// copyGrace is how long a copy shares its source's message before it gets
	// its own. A move is a copy and a delete moments apart: it never splits.
	copyGrace     = time.Minute
	copyScanEvery = 30 * time.Second
	copyBatch     = 100
)

// RunCopySplitter gives every copied object its own message in the storage
// channel, made by Telegram forwarding the source message: no bytes are
// uploaded. Until then a copy shares the message, so deleting the message in
// Telegram would lose both.
func (s *Store) RunCopySplitter(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(copyScanEvery)
		defer ticker.Stop()
		for {
			if err := s.splitCopies(ctx); err != nil && ctx.Err() == nil {
				s.log.Error("give copies their own messages", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (s *Store) splitCopies(ctx context.Context) error {
	copies, err := s.meta.SharedCopies(ctx, time.Now().Add(-copyGrace), copyBatch)
	if err != nil {
		return err
	}
	for _, c := range copies {
		var old ref
		if err := json.Unmarshal([]byte(c.Blob.Ref), &old); err != nil {
			return fmt.Errorf("bad telegram blob ref: %w", err)
		}
		msgID, err := s.forwardOwn(ctx, old.MsgID)
		if err != nil {
			return fmt.Errorf("copy message %d for %s/%s: %w", old.MsgID, c.Bucket, c.Key, err)
		}
		// File fields are left out: they are only valid for the account that
		// uploaded, and are looked up from the message when first read.
		raw, err := json.Marshal(ref{MsgID: msgID, PhotoSize: old.PhotoSize})
		if err != nil {
			return err
		}
		replaced, err := s.meta.ReplaceBlob(ctx, c.Bucket, c.Key, c.Blob.ID, string(raw), c.Blob.Size)
		if err != nil || !replaced {
			// Deleted or rewritten meanwhile: the new message is not needed.
			s.deleteQuietly(s.primary, msgID)
			if err != nil {
				return err
			}
			continue
		}
		s.log.Info("copy got its own message", "object", c.Bucket+"/"+c.Key, "msg", msgID, "from", old.MsgID)
		s.wakeReplicators()
	}
	return nil
}

// forwardOwn copies a message of the storage channel into the same channel.
// The channel inbox must not take the copy for a file a person posted, so the
// forward happens under the inbox lock and its id is remembered first.
func (s *Store) forwardOwn(ctx context.Context, msgID int) (int, error) {
	s.inboxMu.Lock()
	defer s.inboxMu.Unlock()
	randomID := randomInt64()
	res, err := s.primary.Account.API.MessagesForwardMessages(ctx, &tg.MessagesForwardMessagesRequest{
		Silent:     true,
		DropAuthor: true,
		FromPeer:   s.primary.Channel.peer(),
		ID:         []int{msgID},
		RandomID:   []int64{randomID},
		ToPeer:     s.primary.Channel.peer(),
	})
	if err != nil {
		return 0, fmt.Errorf("forward: %w", err)
	}
	for _, u := range updateList(res) {
		if m, ok := u.(*tg.UpdateMessageID); ok && m.RandomID == randomID {
			s.ownMsgs[m.ID] = true
			return m.ID, nil
		}
	}
	return 0, errors.New("forward returned no message id")
}
