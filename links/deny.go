package links

import (
	"errors"
	"io/fs"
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
// every host, any other entry denies its Site.
type DenyFile struct {
	path string
	now  func() time.Time

	mu     sync.Mutex
	loaded bool
	at     time.Time
	all    bool
	sites  map[string]bool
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
	return f.all || f.sites[Site(host)]
}

// load reads the file. A missing file is an empty list: a key removed from
// the ConfigMap lifts the denial. Any other error keeps the list read before:
// a broken volume must not lift it. Reads come once per DenyReload, so the
// warning does too.
func (f *DenyFile) load() {
	b, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		b, err = nil, nil
	}
	if err != nil {
		log.WithError(err).Warn("failed to read link deny hosts, keeping the hosts read before")
		return
	}
	f.all, f.sites = false, map[string]bool{}
	for _, e := range strings.FieldsFunc(string(b), func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		if e == "*" {
			f.all = true
		} else {
			f.sites[Site(e)] = true
		}
	}
}
