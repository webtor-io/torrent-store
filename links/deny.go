package links

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	log "github.com/sirupsen/logrus"
)

// DenyReload is how often a DenyFile reads its file again.
const DenyReload = 30 * time.Second

// DenyFile is the file of hosts whose links are refused (key LINK_DENY_HOSTS
// of ConfigMap links), read again every DenyReload, so an edit applies
// without a restart. Entries are split by commas or white space; "*" denies
// every host, an IP literal (bare or in brackets) denies that address, any
// other entry with "/" or ":" is ignored (logged), any other entry denies its
// Site.
type DenyFile struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	loaded  bool
	at      time.Time
	all     bool
	sites   map[string]bool
	missing bool   // the last read found no file
	read    bool   // text holds the file as last parsed
	text    string // to log a load only when the file changed
}

// NewDenyFile reads path lazily; "" is nil, which denies nothing. now nil is
// time.Now.
func NewDenyFile(path string, now func() time.Time) *DenyFile {
	if path == "" {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	return &DenyFile{path: path, now: now}
}

// Path is the file read.
func (f *DenyFile) Path() string { return f.path }

// Denies reports whether links of host are refused.
func (f *DenyFile) Denies(host string) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if now := f.now(); !f.loaded || now.Sub(f.at) >= DenyReload {
		f.loaded, f.at = true, now
		f.load()
	}
	return f.all || f.sites[denyKey(host)]
}

// denyKey is the Site of host, or the canonical form of an IP literal, bare or
// in brackets, so that "2001:DB8:0::1" and "[2001:db8::1]" match.
func denyKey(host string) string {
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return ip.String()
	}
	return Site(host)
}

// load reads the file. A missing file is an empty list: a key removed from
// the ConfigMap lifts the denial. Any other error keeps the list read before:
// a broken volume must not lift it. Reads come once per DenyReload, so the
// warning does too. Info lines come only on a change: the file goes missing,
// comes back, or reads other than before. An entry with "/" or ":" that is not
// an IP literal is a URL or host:port, which matches no Site: it is ignored,
// and said so.
func (f *DenyFile) load() {
	b, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		if !f.missing {
			log.WithField("path", f.path).Info("link deny hosts file is missing, no host is denied")
		}
		f.missing, f.read, f.all, f.sites = true, false, false, nil
		return
	}
	if err != nil {
		log.WithError(err).Warn("failed to read link deny hosts, keeping the hosts read before")
		return
	}
	if f.missing {
		log.WithField("path", f.path).Info("link deny hosts file is back")
		f.missing = false
	}
	if f.read && string(b) == f.text {
		return
	}
	f.read, f.text = true, string(b)
	f.all, f.sites = false, map[string]bool{}
	entries := strings.FieldsFunc(f.text, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	ignored := 0
	for _, e := range entries {
		switch {
		case e == "*":
			f.all = true
		case net.ParseIP(strings.Trim(e, "[]")) != nil:
			f.sites[denyKey(e)] = true
		case strings.ContainsAny(e, "/:"):
			ignored++
			log.WithField("entry", e).Info("link deny hosts: entry ignored, a host name is expected, not a URL or host:port")
		default:
			f.sites[Site(e)] = true
		}
	}
	log.WithField("entries", len(entries)).WithField("ignored", ignored).Info("link deny hosts loaded")
}
