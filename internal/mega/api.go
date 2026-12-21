package mega

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	gomega "github.com/t3rm1n4l/go-mega"
)

// go-mega has no way to copy a file between accounts, and keeps its API
// call unexported, so the few commands for that are sent here directly.
// MEGA copies across accounts by importing a file's public link: the bytes
// stay on MEGA's servers and no transfer quota is used.

const apiURL = "https://g.api.mega.co.nz/cs"

var httpClient = &http.Client{Timeout: 2 * time.Minute}

// apiErrors maps MEGA's numeric answers to go-mega's errors, so errors.Is
// works the same for both paths.
var apiErrors = map[int]error{
	-3: gomega.EAGAIN, -4: gomega.ERATELIMIT, -9: gomega.ENOENT, -11: gomega.EACCESS,
	-15: gomega.ESID, -16: gomega.EBLOCKED, -17: gomega.EOVERQUOTA,
}

func apiError(code int) error {
	if err, ok := apiErrors[code]; ok {
		return err
	}
	return fmt.Errorf("MEGA error %d", code)
}

// call sends one command as account a and decodes its result into out.
// Busy and rate-limit answers are retried.
func (a *account) call(ctx context.Context, cmd, out any) error {
	body, err := json.Marshal([]any{cmd})
	if err != nil {
		return err
	}
	delay := time.Second
	for attempt := 0; ; attempt++ {
		err = a.callOnce(ctx, body, out)
		if !(errors.Is(err, gomega.EAGAIN) || errors.Is(err, gomega.ERATELIMIT)) || attempt == 5 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
	}
}

func (a *account) callOnce(ctx context.Context, body []byte, out any) error {
	url := fmt.Sprintf("%s?id=%d&sid=%s", apiURL, rand.Uint32(), a.m.GetSessionID())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("MEGA API: HTTP %d", resp.StatusCode)
	}
	// The whole answer is a number when the request failed, otherwise one
	// result per command, which is itself a number when that command failed.
	var code int
	if json.Unmarshal(raw, &code) == nil {
		return apiError(code)
	}
	var results []json.RawMessage
	if err := json.Unmarshal(raw, &results); err != nil || len(results) != 1 {
		return fmt.Errorf("MEGA API: unexpected answer %.200q", raw)
	}
	if json.Unmarshal(results[0], &code) == nil {
		if code < 0 {
			return apiError(code)
		}
		return nil
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(results[0], out)
}

// exportFile makes a public link to n and returns its public handle and the
// file's key. unexport must follow, so the link does not stay open.
func (a *account) exportFile(n *gomega.Node) (handle string, key []byte, err error) {
	link, err := a.m.Link(n, true)
	if err != nil {
		return "", nil, err
	}
	// The link looks like https://mega.co.nz/#!handle!key.
	_, frag, _ := strings.Cut(link, "#!")
	handle, k, ok := strings.Cut(frag, "!")
	if !ok || handle == "" {
		return "", nil, fmt.Errorf("unexpected MEGA link %q", link)
	}
	key, err = base64.RawURLEncoding.DecodeString(k)
	if err != nil || len(key) != 32 {
		return "", nil, fmt.Errorf("unexpected MEGA file key in link")
	}
	return handle, key, nil
}

func (a *account) unexport(ctx context.Context, h string) error {
	return a.call(ctx, map[string]any{"a": "l", "n": h, "d": 1}, nil)
}

// importFile puts the file behind a public handle into a's folder under
// name and returns the new file's handle.
func (a *account) importFile(ctx context.Context, publicHandle string, key []byte, name string) (string, error) {
	attr, err := fileAttr(key, name)
	if err != nil {
		return "", err
	}
	encKey, err := encryptKey(a.m.GetMasterKey(), key)
	if err != nil {
		return "", err
	}
	cmd := map[string]any{
		"a": "p",
		"t": a.folder.GetHash(),
		"n": []map[string]any{{"ph": publicHandle, "t": 0, "a": attr, "k": encKey}},
	}
	var res struct {
		F []struct {
			H string `json:"h"`
		} `json:"f"`
	}
	if err := a.call(ctx, cmd, &res); err != nil {
		return "", err
	}
	if len(res.F) != 1 || res.F[0].H == "" {
		return "", errors.New("MEGA import returned no file")
	}
	return res.F[0].H, nil
}

// fileAttr encrypts a file's attributes the way MEGA expects: "MEGA" and
// the JSON, zero padded, AES-CBC with the file key folded to 128 bits.
func fileAttr(key []byte, name string) (string, error) {
	k := make([]byte, 16)
	for i := range k {
		k[i] = key[i] ^ key[i+16]
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(map[string]string{"n": name})
	if err != nil {
		return "", err
	}
	buf := append([]byte("MEGA"), data...)
	if pad := len(buf) % 16; pad != 0 {
		buf = append(buf, make([]byte, 16-pad)...)
	}
	cipher.NewCBCEncrypter(block, make([]byte, 16)).CryptBlocks(buf, buf)
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// encryptKey encrypts a file key with an account's master key, each 16
// bytes on their own (AES-ECB), as MEGA stores node keys.
func encryptKey(master, key []byte) (string, error) {
	block, err := aes.NewCipher(master)
	if err != nil {
		return "", err
	}
	out := make([]byte, len(key))
	for i := 0; i < len(key); i += 16 {
		block.Encrypt(out[i:i+16], key[i:i+16])
	}
	return base64.RawURLEncoding.EncodeToString(out), nil
}
