package links

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CacheControl is what the source said about caching the file.
type CacheControl struct {
	NoStore bool  `json:"nostore,omitempty"`
	MaxAge  int64 `json:"maxage,omitempty"` // max-age=0 is written as nostore (rest-api linkDescriptor)
}

// Descriptor is the immutable record stored under a link ID. The field order
// is the canonical order of its JSON.
type Descriptor struct {
	V     int           `json:"v"`
	K     string        `json:"k"`
	SK    string        `json:"sk"`
	Src   string        `json:"src"`
	Size  int64         `json:"size"`
	Type  string        `json:"type"`
	Name  string        `json:"name"`
	ETag  string        `json:"etag,omitempty"`
	MTime string        `json:"mtime,omitempty"`
	FP    string        `json:"fp"`
	CC    *CacheControl `json:"cc,omitempty"`
}

// Encode writes the canonical JSON of d: field order of Descriptor, no HTML
// escaping (an address with "&" stays as is), no trailing newline.
func Encode(d *Descriptor) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(d); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// Parse accepts only canonical bytes: whatever Encode would not write back
// byte for byte (spaces, another field order, unknown or repeated fields, data
// after the object, other escaping) is ErrInvalid.
func Parse(b []byte) (*Descriptor, error) {
	if len(b) > MaxDescriptor {
		return nil, fmt.Errorf("%w: over %d bytes", ErrInvalid, MaxDescriptor)
	}
	d := new(Descriptor)
	if err := json.Unmarshal(b, d); err != nil {
		return nil, fmt.Errorf("%w: not JSON of a descriptor", ErrInvalid)
	}
	if c, err := Encode(d); err != nil || !bytes.Equal(c, b) {
		return nil, fmt.Errorf("%w: not canonical", ErrInvalid)
	}
	return d, nil
}

// ID is the link ID the descriptor belongs under.
func (d *Descriptor) ID() string {
	return ID(d.SK, VersionKey(d.Size, Validator(d.ETag, d.MTime), d.Type))
}

// Host is the host name of the source, without port and brackets.
func (d *Descriptor) Host() string {
	u, err := url.Parse(d.Src)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// HostFP is the fph of the descriptor: its fp bound to the site of its source.
func (d *Descriptor) HostFP() string {
	return HostFP(d.FP, Site(d.Host()))
}

// Secure reports whether the source is fetched over https.
func (d *Descriptor) Secure() bool {
	return strings.HasPrefix(d.Src, "https://")
}

// Verify checks that d is a valid descriptor stored under id. The error names
// the first failed field and never the address.
func Verify(id string, d *Descriptor) error {
	ext := Ext(d.Type)
	norm, err := Normalize(d.Src)
	for _, c := range []struct {
		ok    bool
		field string
	}{
		{d.V == 1, "v"},
		{d.K == KindDirect, "k"},
		{err == nil && norm == d.Src, "src"},
		{d.SK == SourceKey(d.Src), "sk"},
		{d.Size > 0, "size"},
		{ext != "", "type"},
		{nameOK(d.Name, ext), "name"},
		{Validator(d.ETag, d.MTime) != "", "validator"},
		{lowerHex(d.FP, 64), "fp"},
		{d.CC == nil || d.CC.MaxAge >= 0, "cc"},
		{id == d.ID(), "id"},
	} {
		if !c.ok {
			return fmt.Errorf("%w: %s", ErrInvalid, c.field)
		}
	}
	return nil
}

// nameOK: 1–255 bytes of UTF-8, no path separators, control characters,
// format characters (Cf: bidi overrides such as U+202E, which make
// "a<U+202E>exe.mp4" display as "a4pm.exe"; zero-width U+200B) or line and
// paragraph separators (Zl, Zp);
// ends with "."+ext and has something before it. The name source (m2t
// mediaName) strips these before the descriptor is built, so an honest file
// never hits this refusal.
func nameOK(name, ext string) bool {
	suffix := "." + ext
	bad := func(r rune) bool {
		return r == '/' || r == '\\' || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
	}
	return len(name) <= 255 && utf8.ValidString(name) && !strings.ContainsFunc(name, bad) &&
		strings.HasSuffix(name, suffix) && len(name) > len(suffix)
}
