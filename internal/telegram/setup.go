package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"teles3/internal/meta"
)

// Roles says what each signed-in account does.
type Roles struct {
	Primary      string   // owns the storage channel and uploads
	Helpers      []string // join the storage channel and share uploads and downloads
	Backups      []string // keep a copy of every blob in their own channel
	StorageTitle string
	BackupTitle  string
}

func (r Roles) All() []string {
	return append(append([]string{r.Primary}, r.Helpers...), r.Backups...)
}

func (r Roles) Validate() error {
	seen := map[string]bool{}
	for _, name := range r.All() {
		if !ValidAccountName(name) {
			return fmt.Errorf("invalid account name %q", name)
		}
		if seen[name] {
			return fmt.Errorf("account %q has more than one role", name)
		}
		seen[name] = true
	}
	return nil
}

func loadSetting(ctx context.Context, m *meta.Store, key string, v any) (bool, error) {
	raw, err := m.Setting(ctx, key)
	if errors.Is(err, meta.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(raw), v)
}

func saveSetting(ctx context.Context, m *meta.Store, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return m.SetSetting(ctx, key, string(b))
}

// Setup connects the accounts to their channels, creating and joining
// channels on first start, and returns the store.
func Setup(ctx context.Context, accounts map[string]*Account, roles Roles, m *meta.Store, opts StoreOptions, log *slog.Logger) (*Store, error) {
	primaryAcc := accounts[roles.Primary]
	storage, err := storageChannel(ctx, primaryAcc, roles.StorageTitle, m, log)
	if err != nil {
		return nil, err
	}
	primary := Member{Account: primaryAcc, Channel: storage}

	join := func(name string) (Member, error) {
		acc := accounts[name]
		key := "acct:" + name + ":storage"
		var ch Channel
		ok, err := loadSetting(ctx, m, key, &ch)
		if err != nil {
			return Member{}, err
		}
		if ok && ch.ID == storage.ID && CheckChannel(ctx, acc.API, ch) == nil {
			return Member{Account: acc, Channel: ch}, nil
		}
		link, err := InviteLink(ctx, primaryAcc.API, storage)
		if err != nil {
			return Member{}, err
		}
		if ch, err = JoinByInvite(ctx, acc.API, link); err != nil {
			log.Warn("joining by invite link failed, adding the account directly", "account", name, "err", err)
			if ch, err = AddMember(ctx, primaryAcc.API, storage, acc); err != nil {
				return Member{}, fmt.Errorf("account %s: %w", name, err)
			}
		}
		if ch.ID != storage.ID {
			return Member{}, fmt.Errorf("account %s joined channel %d instead of %d", name, ch.ID, storage.ID)
		}
		log.Info("account joined the storage channel", "account", name)
		return Member{Account: acc, Channel: ch}, saveSetting(ctx, m, key, ch)
	}

	var helpers []Member
	for _, name := range roles.Helpers {
		h, err := join(name)
		if err != nil {
			return nil, err
		}
		helpers = append(helpers, h)
	}
	// Every account keeps its own copy of every file, so losing the storage
	// channel or any one account loses nothing. Backup accounts do only that.
	var backups []Backup
	replicate := func(name string, src Member) error {
		replica, err := replicaChannel(ctx, src.Account, roles.BackupTitle, m, log)
		if err != nil {
			return fmt.Errorf("account %s: %w", name, err)
		}
		backups = append(backups, Backup{Name: name, Storage: src, Replica: Member{Account: src.Account, Channel: replica}})
		return nil
	}
	if err := replicate(roles.Primary, primary); err != nil {
		return nil, err
	}
	for i, name := range roles.Helpers {
		if err := replicate(name, helpers[i]); err != nil {
			return nil, err
		}
	}
	posters := slices.Clone(helpers)
	for _, name := range roles.Backups {
		src, err := join(name)
		if err != nil {
			return nil, err
		}
		if err := replicate(name, src); err != nil {
			return nil, err
		}
		posters = append(posters, src)
	}
	// Helpers upload; every account may also post files and commands by hand,
	// which matters when a person's own account is a backup.
	if len(posters) > 0 {
		ids := make([]int64, len(posters))
		for i, p := range posters {
			ids[i] = p.Account.User.ID
		}
		if err := GrantPosting(ctx, primaryAcc.API, storage, ids); err != nil {
			return nil, err
		}
	}
	return NewStore(primary, helpers, backups, m, opts), nil
}

func storageChannel(ctx context.Context, acc *Account, title string, m *meta.Store, log *slog.Logger) (Channel, error) {
	var ch Channel
	ok, err := loadSetting(ctx, m, "tg_channel", &ch)
	if err != nil {
		return ch, err
	}
	if ok {
		if err := CheckChannel(ctx, acc.API, ch); err != nil {
			return ch, err
		}
		// After promote the storage channel is a former backup channel.
		return ch, SetTitle(ctx, acc.API, ch, title)
	}
	if _, found, err := FindChannel(ctx, acc.API, title); err != nil {
		return ch, err
	} else if found {
		return ch, fmt.Errorf("a channel named %q already exists but the local metadata is empty: run `teles3 restore` to recover it, or set TELES3_CHANNEL_TITLE to start a new one", title)
	}
	if ch, err = CreateChannel(ctx, acc.API, title); err != nil {
		return ch, err
	}
	log.Info("created storage channel", "account", acc.Name, "title", title, "channel_id", ch.ID)
	return ch, saveSetting(ctx, m, "tg_channel", ch)
}

// replicaChannel finds or creates an account's own backup channel. A channel
// found by title is reused: copies already in it are simply not tracked and
// new ones are made.
func replicaChannel(ctx context.Context, acc *Account, title string, m *meta.Store, log *slog.Logger) (Channel, error) {
	key := "acct:" + acc.Name + ":replica"
	var ch Channel
	ok, err := loadSetting(ctx, m, key, &ch)
	if err != nil {
		return ch, err
	}
	if ok {
		return ch, CheckChannel(ctx, acc.API, ch)
	}
	ch, found, err := FindChannel(ctx, acc.API, title)
	if err != nil {
		return ch, err
	}
	if !found {
		if ch, err = CreateChannel(ctx, acc.API, title); err != nil {
			return ch, err
		}
		log.Info("created backup channel", "account", acc.Name, "title", title, "channel_id", ch.ID)
	}
	return ch, saveSetting(ctx, m, key, ch)
}
