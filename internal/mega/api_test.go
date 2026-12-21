package mega

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"
)

func TestFileAttrDecrypts(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	enc, err := fileAttr(key, "blob-x.bin")
	if err != nil {
		t.Fatal(err)
	}
	buf, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil || len(buf)%16 != 0 {
		t.Fatalf("attr %q: %v", enc, err)
	}
	k := make([]byte, 16)
	for i := range k {
		k[i] = key[i] ^ key[i+16]
	}
	block, _ := aes.NewCipher(k)
	cipher.NewCBCDecrypter(block, make([]byte, 16)).CryptBlocks(buf, buf)
	if got := string(bytes.TrimRight(buf, "\x00")); got != `MEGA{"n":"blob-x.bin"}` {
		t.Fatalf("decrypted attr %q", got)
	}
}

func TestEncryptKeyIsBlockwise(t *testing.T) {
	master, key := make([]byte, 16), make([]byte, 32)
	rand.Read(master)
	rand.Read(key)
	enc, err := encryptKey(master, key)
	if err != nil {
		t.Fatal(err)
	}
	buf, _ := base64.RawURLEncoding.DecodeString(enc)
	block, _ := aes.NewCipher(master)
	for i := 0; i < 32; i += 16 {
		block.Decrypt(buf[i:i+16], buf[i:i+16])
	}
	if !bytes.Equal(buf, key) {
		t.Fatal("key does not decrypt back")
	}
}

func TestRefLocs(t *testing.T) {
	rf, err := parseRef(`{"a":"m1","h":"x","c":[{"a":"m2","h":"y"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if l := rf.locs(); len(l) != 2 || l[0] != (loc{"m1", "x"}) || l[1] != (loc{"m2", "y"}) {
		t.Fatalf("locs %v", l)
	}
	if _, err := parseRef(`{"a":"m1"}`); err == nil {
		t.Fatal("a ref without a handle must fail")
	}
}

// TestLiveReplicate runs against real MEGA accounts: set
// MEGAS3_LIVE_DIR to a data dir and MEGAS3_LIVE_ACCOUNTS to two or more
// account names there. It uploads a small blob, copies it, reads each copy
// on its own and deletes everything.
func TestLiveReplicate(t *testing.T) {
	dir, names := os.Getenv("MEGAS3_LIVE_DIR"), strings.Fields(os.Getenv("MEGAS3_LIVE_ACCOUNTS"))
	if dir == "" || len(names) < 2 {
		t.Skip("set MEGAS3_LIVE_DIR and MEGAS3_LIVE_ACCOUNTS for the live MEGA test")
	}
	ctx := context.Background()
	s, failed, err := Open(ctx, dir, names, Options{})
	if err != nil || len(failed) > 0 {
		t.Fatalf("open: %v %v", err, failed)
	}
	data := make([]byte, 3<<20+12345)
	rand.Read(data)
	raw, err := s.Put(ctx, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	t.Log("uploaded", raw)
	copied, err := s.Replicate(ctx, raw, int64(len(data)), len(names))
	t.Log("copied", copied)
	defer func() {
		if err := s.Delete(ctx, []string{copied}); err != nil {
			t.Error("delete:", err)
		}
	}()
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Healthy(copied); n != len(names) {
		t.Fatalf("healthy copies %d, want %d", n, len(names))
	}
	rf, _ := parseRef(copied)
	for _, l := range rf.locs() {
		// Each copy is read alone, through a ref naming only it; the new
		// node may take a moment to reach the account's file list.
		one := `{"a":"` + l.Account + `","h":"` + l.Handle + `"}`
		var buf bytes.Buffer
		for try := 0; ; try++ {
			buf.Reset()
			err = s.ReadRange(ctx, one, int64(len(data)), 1000, int64(len(data))-2000, &buf)
			if err == nil || try == 20 {
				break
			}
			waitEvents(s, l.Account)
		}
		if err != nil {
			t.Fatalf("read copy %v: %v", l, err)
		}
		if !bytes.Equal(buf.Bytes(), data[1000:len(data)-1000]) {
			t.Fatalf("copy %v holds other bytes", l)
		}
		t.Log("copy read back:", l.Account)
	}
}

// waitEvents gives an account a moment to learn about a new file from
// MEGA's event stream.
func waitEvents(s *Store, account string) {
	if a, ok := s.accounts[account]; ok {
		ch := a.m.WaitEventsStart()
		a.m.WaitEvents(ch, 3*time.Second)
	}
}
