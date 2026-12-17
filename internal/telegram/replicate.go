package telegram

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/gotd/td/tg"

	"teles3/internal/meta"
)

const replicateBatch = 100

// RunReplicators keeps every backup account's channel in step with the
// storage channel until ctx ends. Copies are forwards: Telegram duplicates the
// message on its side, nothing is uploaded again.
func (s *Store) RunReplicators(ctx context.Context) {
	for i, b := range s.backups {
		go s.replicate(ctx, b, s.wake[i])
	}
}

func (s *Store) replicate(ctx context.Context, b Backup, wake <-chan struct{}) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := s.replicateOnce(ctx, b); err != nil && ctx.Err() == nil {
			s.log.Error("replicate to backup", "account", b.Name, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
			// Let a burst of uploads finish, then copy them in one batch.
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
	}
}

func (s *Store) replicateOnce(ctx context.Context, b Backup) error {
	for {
		missing, err := s.meta.MissingReplicas(ctx, b.Name, replicateBatch)
		if err != nil {
			return err
		}
		if len(missing) == 0 {
			break
		}
		copied, err := forward(ctx, b, missing)
		if err != nil {
			// One bad message must not stall the rest: retry one by one.
			copied = map[int]int{}
			for _, id := range missing {
				one, err := forward(ctx, b, []int{id})
				if err != nil {
					s.log.Warn("cannot copy blob to backup", "account", b.Name, "msg", id, "err", err)
					continue
				}
				copied[id] = one[id]
			}
		}
		if len(copied) == 0 {
			break
		}
		if err := s.meta.AddReplicas(ctx, b.Name, copied); err != nil {
			return err
		}
		s.log.Info("copied blobs to backup", "account", b.Name, "count", len(copied))
		if len(copied) < len(missing) {
			break
		}
	}
	// Copies whose blob was deleted while they were being made.
	orphans, err := s.meta.OrphanReplicas(ctx, b.Name, replicateBatch)
	if err != nil || len(orphans) == 0 {
		return err
	}
	if err := deleteMessages(ctx, b.Replica, orphans); err != nil {
		return err
	}
	return s.meta.DeleteReplicas(ctx, b.Name, orphans)
}

// forward copies messages from the storage channel into the backup's channel
// and maps each source message id to its copy.
func forward(ctx context.Context, b Backup, ids []int) (map[int]int, error) {
	randomIDs := make([]int64, len(ids))
	byRandom := make(map[int64]int, len(ids))
	for i, id := range ids {
		randomIDs[i] = randomInt64()
		byRandom[randomIDs[i]] = id
	}
	res, err := b.Storage.Account.API.MessagesForwardMessages(ctx, &tg.MessagesForwardMessagesRequest{
		Silent:     true,
		DropAuthor: true,
		FromPeer:   b.Storage.Channel.peer(),
		ID:         ids,
		RandomID:   randomIDs,
		ToPeer:     b.Replica.Channel.peer(),
	})
	if err != nil {
		return nil, fmt.Errorf("forward: %w", err)
	}
	out := map[int]int{}
	for _, u := range updateList(res) {
		if m, ok := u.(*tg.UpdateMessageID); ok {
			if src, ok := byRandom[m.RandomID]; ok {
				out[src] = m.ID
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("forward returned no message ids")
	}
	return out, nil
}

// UploadBackup stores a metadata snapshot in the storage channel and in every
// backup channel, pins it there and removes the previous snapshot.
func (s *Store) UploadBackup(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	name := fmt.Sprintf("teles3-meta-%s.db", time.Now().UTC().Format("20060102-150405"))
	msg, _, err := s.sendFile(ctx, s.primary, name, f, info.Size())
	if err != nil {
		return err
	}
	if err := s.pinReplacing(ctx, s.primary, msg.ID, "tg_backup_msg"); err != nil {
		return err
	}
	var errs []error
	for _, b := range s.backups {
		copied, err := forward(ctx, b, []int{msg.ID})
		if err != nil {
			errs = append(errs, fmt.Errorf("backup %s: %w", b.Name, err))
			continue
		}
		if err := s.pinReplacing(ctx, b.Replica, copied[msg.ID], "acct:"+b.Name+":backup_msg"); err != nil {
			errs = append(errs, fmt.Errorf("backup %s: %w", b.Name, err))
		}
	}
	return errors.Join(errs...)
}

// pinReplacing pins msgID in the member's channel and deletes the message the
// setting pointed at before.
func (s *Store) pinReplacing(ctx context.Context, m Member, msgID int, setting string) error {
	if _, err := m.Account.API.MessagesUpdatePinnedMessage(ctx, &tg.MessagesUpdatePinnedMessageRequest{
		Silent: true, Peer: m.Channel.peer(), ID: msgID,
	}); err != nil {
		return fmt.Errorf("pin: %w", err)
	}
	prev, err := s.meta.Setting(ctx, setting)
	if err != nil && !errors.Is(err, meta.ErrNotFound) {
		return err
	}
	if err := s.meta.SetSetting(ctx, setting, strconv.Itoa(msgID)); err != nil {
		return err
	}
	if old, err := strconv.Atoi(prev); err == nil && old != msgID {
		if err := deleteMessages(ctx, m, []int{old}); err != nil {
			s.log.Warn("delete previous metadata backup", "account", m.Account.Name, "msg", old, "err", err)
		}
	}
	return nil
}
