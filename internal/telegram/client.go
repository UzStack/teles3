// Package telegram stores blobs as documents in a private Telegram channel.
// Several accounts can share the work: helpers download in parallel, backups
// keep their own copy of every blob.
package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
)

type Config struct {
	APIID   int
	APIHash string
	DataDir string
}

var accountName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

func ValidAccountName(name string) bool { return accountName.MatchString(name) }

// SessionPath is where an account's Telegram session is kept.
func SessionPath(dataDir, account string) string {
	return filepath.Join(dataDir, "accounts", account, "session.json")
}

// NewClient builds a client for one account. Requests that hit FLOOD_WAIT
// are retried after the wait Telegram asks for, and those Telegram failed on
// its side a few times with backoff.
func NewClient(cfg Config, account string) (*telegram.Client, error) {
	if cfg.APIID == 0 || cfg.APIHash == "" {
		return nil, errors.New("TELES3_API_ID and TELES3_API_HASH are required (get them at https://my.telegram.org)")
	}
	if !ValidAccountName(account) {
		return nil, fmt.Errorf("invalid account name %q: use lower-case letters, digits, '-' and '_'", account)
	}
	path := SessionPath(cfg.DataDir, account)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return telegram.NewClient(cfg.APIID, cfg.APIHash, telegram.Options{
		SessionStorage: &session.FileStorage{Path: path},
		Middlewares: []telegram.Middleware{
			floodwait.NewSimpleWaiter(),
			retryInternal([]time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}),
		},
		Device: telegram.DeviceConfig{
			DeviceModel:   "TeleS3 server",
			SystemVersion: "Linux",
			AppVersion:    "1.0",
		},
	}), nil
}

// RequireAuth fails when the session is not signed in, so the server never
// prompts for a login code.
func RequireAuth(ctx context.Context, c *telegram.Client, account string) (*tg.User, error) {
	status, err := c.Auth().Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("account %s: auth status: %w", account, err)
	}
	if !status.Authorized {
		return nil, fmt.Errorf("account %s is not signed in: run `teles3 login %s` first", account, account)
	}
	return status.User, nil
}

// Account is a running, signed-in client.
type Account struct {
	Name   string
	Client *telegram.Client
	API    *tg.Client
	User   *tg.User
}

// StartAccounts connects every named account. The clients run until ctx is
// cancelled; wait returns once all of them have stopped.
func StartAccounts(ctx context.Context, cfg Config, names []string, log *slog.Logger) (accounts map[string]*Account, wait func(), err error) {
	accounts = map[string]*Account{}
	// Every client is built before any starts, so a config error leaves
	// nothing running and callers can still defer wait.
	for _, name := range names {
		client, err := NewClient(cfg, name)
		if err != nil {
			return nil, func() {}, err
		}
		accounts[name] = &Account{Name: name, Client: client, API: client.API()}
	}
	done := make(chan struct{}, len(names))
	ready := make(chan error, len(names))
	for _, name := range names {
		acc := accounts[name]
		client := acc.Client
		go func() {
			defer func() { done <- struct{}{} }()
			signalled := false
			err := client.Run(ctx, func(ctx context.Context) error {
				user, err := RequireAuth(ctx, client, name)
				if err != nil {
					return err
				}
				acc.User = user
				signalled = true
				ready <- nil
				<-ctx.Done()
				return nil
			})
			if !signalled {
				ready <- fmt.Errorf("account %s: %w", name, err)
			} else if err != nil && ctx.Err() == nil {
				log.Error("telegram client stopped", "account", name, "err", err)
			}
		}()
	}
	wait = func() {
		for range names {
			<-done
		}
	}
	var errs []error
	for range names {
		if err := <-ready; err != nil {
			errs = append(errs, err)
		}
	}
	return accounts, wait, errors.Join(errs...)
}

// LoginWith signs in, asking a for the phone, code and password.
func LoginWith(ctx context.Context, c *telegram.Client, a auth.UserAuthenticator) (*tg.User, error) {
	status, err := c.Auth().Status(ctx)
	if err != nil {
		return nil, err
	}
	if status.Authorized {
		return status.User, nil
	}
	if err := auth.NewFlow(a, auth.SendCodeOptions{}).Run(ctx, c.Auth()); err != nil {
		return nil, err
	}
	return c.Self(ctx)
}
