// Package mega keeps object blobs as files in the "MegaS3" folder of one or
// more MEGA accounts.
package mega

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	gomega "github.com/t3rm1n4l/go-mega"
)

// Session is what a login leaves on disk. The password is never kept: the
// session id and master key are enough to resume, and logging the session
// out from MEGA's settings revokes them.
type Session struct {
	Email string `json:"email"`
	SID   string `json:"sid"`
	Key   []byte `json:"key"`
}

var accountName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

func ValidAccountName(name string) bool { return accountName.MatchString(name) }

func sessionDir(dataDir string) string { return filepath.Join(dataDir, "accounts") }

// SessionPath is where the session of account name is stored.
func SessionPath(dataDir, name string) string {
	return filepath.Join(sessionDir(dataDir), name+".json")
}

// Accounts lists the accounts that have a stored session, sorted.
func Accounts(dataDir string) ([]string, error) {
	entries, err := os.ReadDir(sessionDir(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if ok && !e.IsDir() && ValidAccountName(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

func LoadSession(dataDir, name string) (Session, error) {
	var s Session
	b, err := os.ReadFile(SessionPath(dataDir, name))
	if errors.Is(err, os.ErrNotExist) {
		return s, fmt.Errorf("%s akkauntiga kirilmagan: megas3 account add %s", name, name)
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil || s.SID == "" || len(s.Key) == 0 {
		return s, fmt.Errorf("account %s: damaged session file %s", name, SessionPath(dataDir, name))
	}
	return s, nil
}

// SaveSession writes the session readable by its owner only.
func SaveSession(dataDir, name string, s Session) error {
	if err := os.MkdirAll(sessionDir(dataDir), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	path := SessionPath(dataDir, name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func RemoveSession(dataDir, name string) error {
	err := os.Remove(SessionPath(dataDir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ErrTwoFactor means the account needs its 6-digit authenticator code.
var ErrTwoFactor = gomega.EMFAREQUIRED

// Login signs in with a password (and the authenticator code when the
// account has two-factor login on, else "") and returns the session to keep.
func Login(email, password, code string) (Session, error) {
	m := newClient()
	if err := m.MultiFactorLogin(email, password, code); err != nil {
		if errors.Is(err, gomega.ENOENT) {
			return Session{}, errors.New("email yoki parol noto'g'ri")
		}
		return Session{}, err
	}
	return Session{Email: strings.ToLower(email), SID: m.GetSessionID(), Key: m.GetMasterKey()}, nil
}

func newClient() *gomega.Mega {
	m := gomega.New()
	// Many chunks go to the same storage host at once; the library's default
	// transport keeps only two idle connections per host.
	m.SetClient(&http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
	}})
	// File contents are encrypted either way; TLS also keeps the transfer
	// from being tampered with on the way.
	m.SetHTTPS(true)
	m.SetRetries(5)
	m.SetLogger(nil)
	return m
}
