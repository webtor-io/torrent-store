package links

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestSite(t *testing.T) {
	for host, want := range map[string]string{
		"a.b.example.org": "example.org",
		"EXAMPLE.ORG":     "example.org",
		"example.org.":    "example.org",
		"a.example.lan":   "example.lan",
		"127.0.0.1":       "127.0.0.1",
		"::1":             "::1",
		"org":             "org",
		"localhost":       "localhost",
		// W2-19: ASCII hosts are only lower-cased, IDNA runs on the others; a
		// host IDNA refuses is its lower-cased self.
		"my_host.example.org":                            "example.org",
		"AB--CD.example.org":                             "example.org",
		"\uff25\uff38\uff21\uff2d\uff30\uff2c\uff25.org": "example.org",
		"cdn.ex\u00e4mple.org.":                          "xn--exmple-cua.org",
		"EX\u00c4MPLE\u2488.ORG":                         "ex\u00e4mple\u2488.org",
	} {
		if got := Site(host); got != want {
			t.Errorf("Site(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestDenyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "LINK_DENY_HOSTS")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	clock := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	f := NewDenyFile(path, func() time.Time { return clock })

	write("WWW.Example.ORG, example.net\nexample.lan")
	for _, h := range []string{"cdn.example.org", "example.net", "a.example.lan"} {
		if !f.Denies(h) {
			t.Fatalf("1: %s is not denied", h)
		}
	}
	if f.Denies("thp.test") {
		t.Fatal("1: thp.test is denied")
	}

	write("*")
	if f.Denies("thp.test") {
		t.Fatal("2: re-read before DenyReload")
	}
	clock = clock.Add(DenyReload)
	if !f.Denies("thp.test") {
		t.Fatal("2: * does not deny thp.test")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(DenyReload)
	if f.Denies("cdn.example.org") {
		t.Fatal("3: a missing file still denies")
	}

	write("example.org")
	clock = clock.Add(DenyReload)
	if !f.Denies("cdn.example.org") {
		t.Fatal("4: example.org is not denied")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := logtest.NewGlobal()
	defer hook.Reset()
	clock = clock.Add(DenyReload)
	if !f.Denies("cdn.example.org") {
		t.Fatal("4: a read error dropped the list")
	}
	if len(hook.AllEntries()) != 1 || hook.LastEntry().Level != log.WarnLevel {
		t.Fatalf("4: %d log lines, want one warning", len(hook.AllEntries()))
	}

	if NewDenyFile("", nil) != nil {
		t.Fatal("5: no path, yet a DenyFile")
	}
	if (*DenyFile)(nil).Denies("example.org") {
		t.Fatal("5: nil denies")
	}
}

// M7, T4: a load says how many entries it took and which it ignored, once per
// change of the file; a missing file is said once, and so is its return.
func TestDenyFileLogs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "LINK_DENY_HOSTS")
	clock := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	f := NewDenyFile(path, func() time.Time { return clock })
	hook := logtest.NewGlobal()
	defer hook.Reset()
	step := func(name string, want ...string) {
		t.Helper()
		hook.Reset()
		f.Denies("example.org")
		clock = clock.Add(DenyReload)
		var got []string
		for _, e := range hook.AllEntries() {
			if e.Level != log.InfoLevel {
				t.Errorf("%s: %s line %q, want info", name, e.Level, e.Message)
			}
			line, _ := e.String()
			got = append(got, line)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: lines %q, want %d", name, got, len(want))
		}
		for i, w := range want {
			if !strings.Contains(got[i], w) {
				t.Fatalf("%s: line %q lacks %q", name, got[i], w)
			}
		}
	}

	step("missing at start", "is missing")
	step("still missing")
	if err := os.WriteFile(path, []byte("example.org:8080 https://example.net/ example.lan *"), 0o644); err != nil {
		t.Fatal(err)
	}
	step("back", "is back", `entry="example.org:8080"`, `entry="https://example.net/"`, "entries=4 ignored=2")
	if !f.all || f.sites["example.org"] || len(f.sites) != 1 {
		t.Fatalf("sites %v, want example.lan only and *", f.sites)
	}
	step("unchanged")
	if err := os.WriteFile(path, []byte("example.lan"), 0o644); err != nil {
		t.Fatal(err)
	}
	step("changed", "entries=1 ignored=0")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	step("gone", "is missing")
	step("still gone")
}

// R5: an IP literal entry, bare or in brackets, denies that address in any
// spelling; host:port stays ignored.
func TestDenyFileIP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "LINK_DENY_HOSTS")
	for _, c := range []struct {
		entry, host string
		want        bool
	}{
		{"2001:db8::1", "2001:db8::1", true},
		{"[2001:db8::1]", "2001:db8::1", true},
		{"2001:db8::1", "2001:DB8:0::1", true},
		{"2001:db8::1", "2001:db8::2", false},
		{"203.0.113.5", "203.0.113.5", true},
		{"203.0.113.5", "::ffff:203.0.113.5", true},
		{"example.org:8080", "example.org", false},
	} {
		if err := os.WriteFile(path, []byte(c.entry), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := NewDenyFile(path, nil).Denies(c.host); got != c.want {
			t.Errorf("entry %q: Denies(%q) = %v, want %v", c.entry, c.host, got, c.want)
		}
	}
}
