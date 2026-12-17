package telegram

import (
	"context"
	"path/filepath"
	"testing"

	"teles3/internal/meta"
)

func TestSourcesKeepBackupsAsFallback(t *testing.T) {
	ctx := context.Background()
	m, err := meta.Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	member := func(name string, ch int64) Member {
		return Member{Account: &Account{Name: name}, Channel: Channel{ID: ch}}
	}
	primary, helper := member("main", 1), member("helper1", 1)
	backups := []Backup{
		{Name: "main", Storage: primary, Replica: member("main", 2)},
		{Name: "helper1", Storage: helper, Replica: member("helper1", 3)},
		{Name: "bk", Storage: member("bk", 1), Replica: member("bk", 4)},
	}
	if err := m.AddReplicas(ctx, "main", map[int]int{7: 70}); err != nil {
		t.Fatal(err)
	}
	m.AddReplicas(ctx, "helper1", map[int]int{7: 71})
	m.AddReplicas(ctx, "bk", map[int]int{7: 72})

	names := func(srcs []source) (out []string) {
		for _, s := range srcs {
			out = append(out, s.member.Account.Name)
		}
		return out
	}
	for _, tc := range []struct {
		reads            bool
		active, fallback string
	}{
		{false, "[main helper1]", "[main helper1 bk]"},
		{true, "[main helper1 bk]", "[main helper1]"},
	} {
		s := NewStore(primary, []Member{helper}, backups, m, StoreOptions{BackupReads: tc.reads})
		active, fallback := s.sources(ctx, ref{MsgID: 7})
		if got := fmtNames(names(active)); got != tc.active {
			t.Errorf("reads=%v active %s, want %s", tc.reads, got, tc.active)
		}
		if got := fmtNames(names(fallback)); got != tc.fallback {
			t.Errorf("reads=%v fallback %s, want %s", tc.reads, got, tc.fallback)
		}
		if fallback[len(fallback)-1].msg != 72 && !tc.reads {
			t.Error("backup copy must be read from its own message")
		}
	}
}

func fmtNames(n []string) string {
	out := "["
	for i, s := range n {
		if i > 0 {
			out += " "
		}
		out += s
	}
	return out + "]"
}
