package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/gotd/td/telegram/query"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
)

const channelAbout = "TeleS3 storage. Files posted or forwarded here appear in the S3 inbox bucket; do not delete the gateway's own blob-*.bin messages."

// Channel is a channel as one account sees it: access hashes differ per account.
type Channel struct {
	ID         int64 `json:"id"`
	AccessHash int64 `json:"access_hash"`
}

func (c Channel) input() *tg.InputChannel {
	return &tg.InputChannel{ChannelID: c.ID, AccessHash: c.AccessHash}
}

func (c Channel) peer() *tg.InputPeerChannel {
	return &tg.InputPeerChannel{ChannelID: c.ID, AccessHash: c.AccessHash}
}

var errFound = errors.New("found")

// FindChannel looks for a broadcast channel the account created with this title.
func FindChannel(ctx context.Context, api *tg.Client, title string) (Channel, bool, error) {
	return findDialogChannel(ctx, api, func(ch *tg.Channel) bool {
		return ch.Title == title && ch.Creator && ch.Broadcast
	})
}

// findChannelByID finds a channel the account is a member of.
func findChannelByID(ctx context.Context, api *tg.Client, id int64) (Channel, bool, error) {
	return findDialogChannel(ctx, api, func(ch *tg.Channel) bool { return ch.ID == id })
}

func findDialogChannel(ctx context.Context, api *tg.Client, match func(*tg.Channel) bool) (Channel, bool, error) {
	var found Channel
	for _, folder := range []int{0, 1} { // main list and archive
		err := query.GetDialogs(api).FolderID(folder).BatchSize(100).ForEach(ctx, func(ctx context.Context, e dialogs.Elem) error {
			p, ok := e.Peer.(*tg.InputPeerChannel)
			if !ok {
				return nil
			}
			ch, ok := e.Entities.Channel(p.ChannelID)
			if ok && match(ch) {
				found = Channel{ID: ch.ID, AccessHash: ch.AccessHash}
				return errFound
			}
			return nil
		})
		if errors.Is(err, errFound) {
			return found, true, nil
		}
		if err != nil {
			return Channel{}, false, fmt.Errorf("list dialogs: %w", err)
		}
	}
	return Channel{}, false, nil
}

func channelFrom(updates tg.UpdatesClass) (Channel, error) {
	var chats []tg.ChatClass
	switch u := updates.(type) {
	case *tg.Updates:
		chats = u.Chats
	case *tg.UpdatesCombined:
		chats = u.Chats
	}
	for _, c := range chats {
		if ch, ok := c.(*tg.Channel); ok {
			return Channel{ID: ch.ID, AccessHash: ch.AccessHash}, nil
		}
	}
	return Channel{}, errors.New("channel not found in response")
}

func CreateChannel(ctx context.Context, api *tg.Client, title string) (Channel, error) {
	res, err := api.ChannelsCreateChannel(ctx, &tg.ChannelsCreateChannelRequest{Broadcast: true, Title: title, About: channelAbout})
	if err != nil {
		return Channel{}, fmt.Errorf("create channel: %w", err)
	}
	return channelFrom(res)
}

// CheckChannel confirms the account can still reach the channel.
func CheckChannel(ctx context.Context, api *tg.Client, c Channel) error {
	res, err := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{c.input()})
	if err != nil {
		return fmt.Errorf("channel %d is not reachable: %w", c.ID, err)
	}
	for _, chat := range res.GetChats() {
		if ch, ok := chat.(*tg.Channel); ok && ch.ID == c.ID && !ch.Left {
			return nil
		}
	}
	return fmt.Errorf("channel %d was deleted or left", c.ID)
}

// InviteLink returns a link other accounts use to join the channel.
func InviteLink(ctx context.Context, api *tg.Client, c Channel) (string, error) {
	res, err := api.MessagesExportChatInvite(ctx, &tg.MessagesExportChatInviteRequest{Peer: c.peer(), Title: "teles3 accounts"})
	if err != nil {
		return "", fmt.Errorf("export invite: %w", err)
	}
	inv, ok := res.(*tg.ChatInviteExported)
	if !ok {
		return "", fmt.Errorf("unexpected invite %T", res)
	}
	return inv.Link, nil
}

func inviteHash(link string) string {
	for _, sep := range []string{"/+", "joinchat/"} {
		if i := strings.LastIndex(link, sep); i >= 0 {
			return link[i+len(sep):]
		}
	}
	return link
}

// JoinByInvite makes the account a member of the invited channel and returns
// the channel as that account sees it.
func JoinByInvite(ctx context.Context, api *tg.Client, link string) (Channel, error) {
	hash := inviteHash(link)
	check, err := api.MessagesCheckChatInvite(ctx, hash)
	if err != nil {
		return Channel{}, fmt.Errorf("check invite: %w", err)
	}
	if already, ok := check.(*tg.ChatInviteAlready); ok {
		if ch, ok := already.Chat.(*tg.Channel); ok {
			return Channel{ID: ch.ID, AccessHash: ch.AccessHash}, nil
		}
	}
	res, err := api.MessagesImportChatInvite(ctx, hash)
	if err != nil {
		return Channel{}, fmt.Errorf("join channel: %w", err)
	}
	ok, isOK := res.(*tg.MessagesChatInviteJoinResultOk)
	if !isOK {
		return Channel{}, fmt.Errorf("unexpected join result %T", res)
	}
	return channelFrom(ok.Updates)
}

// DownloadBackup saves the pinned metadata snapshot of a channel to path.
func DownloadBackup(ctx context.Context, acc *Account, c Channel, path string) (time.Time, error) {
	full, err := acc.API.ChannelsGetFullChannel(ctx, c.input())
	if err != nil {
		return time.Time{}, fmt.Errorf("get channel: %w", err)
	}
	cf, ok := full.FullChat.(*tg.ChannelFull)
	if !ok || cf.PinnedMsgID == 0 {
		return time.Time{}, errors.New("the channel has no pinned metadata backup")
	}
	msg, err := getMessage(ctx, acc.API, c, cf.PinnedMsgID)
	if err != nil {
		return time.Time{}, err
	}
	doc, err := messageDocument(msg)
	if err != nil {
		return time.Time{}, err
	}
	tmp := path + ".part"
	loc := &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}
	if _, err := acc.Client.Download(loc).WithSize(doc.Size).ToPath(ctx, tmp); err != nil {
		os.Remove(tmp)
		return time.Time{}, fmt.Errorf("download backup: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return time.Time{}, err
	}
	return time.Unix(int64(msg.Date), 0), nil
}

func getMessage(ctx context.Context, api *tg.Client, c Channel, id int) (*tg.Message, error) {
	res, err := api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: c.input(), ID: []tg.InputMessageClass{&tg.InputMessageID{ID: id}},
	})
	if err != nil {
		return nil, fmt.Errorf("get message %d: %w", id, err)
	}
	modified, ok := res.AsModified()
	if !ok {
		return nil, fmt.Errorf("unexpected result %T", res)
	}
	for _, m := range modified.GetMessages() {
		if msg, ok := m.(*tg.Message); ok && msg.ID == id {
			return msg, nil
		}
	}
	return nil, fmt.Errorf("message %d not found", id)
}

// messageFile is the file of a message: its document, or the photo size
// photoSize when that is set.
func messageFile(msg *tg.Message, photoSize string) (ref, error) {
	if photoSize == "" {
		doc, err := messageDocument(msg)
		if err != nil {
			return ref{}, err
		}
		return ref{MsgID: msg.ID, DocID: doc.ID, AccessHash: doc.AccessHash, FileRef: doc.FileReference}, nil
	}
	photo, err := messagePhoto(msg)
	if err != nil {
		return ref{}, err
	}
	return ref{MsgID: msg.ID, DocID: photo.ID, AccessHash: photo.AccessHash, FileRef: photo.FileReference, PhotoSize: photoSize}, nil
}

func messagePhoto(msg *tg.Message) (*tg.Photo, error) {
	media, ok := msg.Media.(*tg.MessageMediaPhoto)
	if !ok {
		return nil, fmt.Errorf("message %d has no photo", msg.ID)
	}
	photo, ok := media.Photo.(*tg.Photo)
	if !ok {
		return nil, fmt.Errorf("message %d photo is empty", msg.ID)
	}
	return photo, nil
}

func messageDocument(msg *tg.Message) (*tg.Document, error) {
	media, ok := msg.Media.(*tg.MessageMediaDocument)
	if !ok {
		return nil, fmt.Errorf("message %d has no document", msg.ID)
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		return nil, fmt.Errorf("message %d document is empty", msg.ID)
	}
	return doc, nil
}

// GrantPosting makes the members admins of the channel allowed to post, edit
// and delete, so they can upload blobs and manage files by hand. Members that already may post are left alone.
func GrantPosting(ctx context.Context, owner *tg.Client, c Channel, userIDs []int64) error {
	want := map[int64]bool{}
	for _, id := range userIDs {
		want[id] = true
	}
	res, err := owner.ChannelsGetParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
		Channel: c.input(), Filter: &tg.ChannelParticipantsRecent{}, Limit: 200,
	})
	if err != nil {
		return fmt.Errorf("list channel members: %w", err)
	}
	list, ok := res.(*tg.ChannelsChannelParticipants)
	if !ok {
		return fmt.Errorf("unexpected member list %T", res)
	}
	for _, p := range list.Participants {
		if a, ok := p.(*tg.ChannelParticipantAdmin); ok && a.AdminRights.PostMessages && a.AdminRights.DeleteMessages {
			delete(want, a.UserID)
		}
	}
	for _, u := range list.Users {
		user, ok := u.(*tg.User)
		if !ok || !want[user.ID] {
			continue
		}
		if _, err := owner.ChannelsEditAdmin(ctx, &tg.ChannelsEditAdminRequest{
			Channel:     c.input(),
			UserID:      user.AsInput(),
			AdminRights: tg.ChatAdminRights{PostMessages: true, EditMessages: true, DeleteMessages: true},
		}); err != nil {
			return fmt.Errorf("let user %d post: %w", user.ID, err)
		}
		delete(want, user.ID)
	}
	if len(want) > 0 {
		return fmt.Errorf("%d account(s) are not members of the storage channel", len(want))
	}
	return nil
}

// AddMember makes the owner add the account to the channel directly. It is
// the way in for accounts Telegram does not let join by invite link, which
// it reports as INVITE_HASH_EXPIRED. The owner finds the account by its phone
// number and, unless it already was one, drops it from its contacts again.
func AddMember(ctx context.Context, owner *tg.Client, c Channel, member *Account) (Channel, error) {
	known, err := isContact(ctx, owner, member.User.ID)
	if err != nil {
		return Channel{}, err
	}
	res, err := owner.ContactsImportContacts(ctx, []tg.InputPhoneContact{{
		ClientID: randomInt64(), Phone: member.User.Phone, FirstName: "teles3 " + member.Name,
	}})
	if err != nil {
		return Channel{}, fmt.Errorf("find account by phone: %w", err)
	}
	var user *tg.User
	for _, u := range res.Users {
		if u, ok := u.(*tg.User); ok && u.ID == member.User.ID {
			user = u
		}
	}
	if user == nil {
		return Channel{}, errors.New("the account cannot be found by its phone number; allow it in its privacy settings")
	}
	if !known {
		defer func() {
			if _, err := owner.ContactsDeleteContacts(context.WithoutCancel(ctx), []tg.InputUserClass{user.AsInput()}); err != nil {
				slog.Warn("remove temporary contact", "account", member.Name, "err", err)
			}
		}()
	}
	if _, err := owner.ChannelsInviteToChannel(ctx, &tg.ChannelsInviteToChannelRequest{
		Channel: c.input(), Users: []tg.InputUserClass{user.AsInput()},
	}); err != nil {
		return Channel{}, fmt.Errorf("add account to channel: %w", err)
	}
	// The new member's dialog list catches up with the invite after a moment.
	for range 10 {
		ch, ok, err := findChannelByID(ctx, member.API, c.ID)
		if err != nil || ok {
			return ch, err
		}
		select {
		case <-ctx.Done():
			return Channel{}, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return Channel{}, errors.New("account was added but does not see the channel")
}

func isContact(ctx context.Context, api *tg.Client, userID int64) (bool, error) {
	res, err := api.ContactsGetContacts(ctx, 0)
	if err != nil {
		return false, fmt.Errorf("list contacts: %w", err)
	}
	list, ok := res.(*tg.ContactsContacts)
	if !ok {
		return false, nil
	}
	for _, c := range list.Contacts {
		if c.UserID == userID {
			return true, nil
		}
	}
	return false, nil
}

// SetTitle renames the channel unless it already has the title.
func SetTitle(ctx context.Context, api *tg.Client, c Channel, title string) error {
	_, err := api.ChannelsEditTitle(ctx, &tg.ChannelsEditTitleRequest{Channel: c.input(), Title: title})
	if tg.IsChatNotModified(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("rename channel: %w", err)
	}
	return nil
}
