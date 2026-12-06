package links

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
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
	Src   string        `json:"src,omitempty"`  // direct only (a direct descriptor always has it)
	Plat  string        `json:"plat,omitempty"` // clip only
	Key   string        `json:"key,omitempty"`  // clip only
	Item  int           `json:"item,omitempty"` // clip only; 0 is not written
	Page  string        `json:"page,omitempty"` // clip only
	Fmt   string        `json:"fmt,omitempty"`  // clip only
	Size  int64         `json:"size"`
	Type  string        `json:"type"`
	Name  string        `json:"name"`
	Desc  string        `json:"desc,omitempty"` // clip only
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

// Origin is the address the descriptor is of: src for direct, page for clip.
// For a clip the host, the site of fph and the host LINK_DENY_HOSTS checks are
// those of the post's page, not of the file its locator points to.
func (d *Descriptor) Origin() string {
	if d.K == KindClip {
		return d.Page
	}
	return d.Src
}

// VersionKey is the version key of the descriptor: its format is the media
// type for direct and the format_id for clip.
func (d *Descriptor) VersionKey() string {
	f := d.Type
	if d.K == KindClip {
		f = d.Fmt
	}
	return VersionKey(d.Size, Validator(d.ETag, d.MTime), f)
}

// ID is the link ID the descriptor belongs under.
func (d *Descriptor) ID() string {
	return ID(d.SK, d.VersionKey())
}

// Host is the host name of the origin, without port and brackets.
func (d *Descriptor) Host() string {
	u, err := url.Parse(d.Origin())
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// HostFP is the fph of the descriptor: its fp bound to the site of its origin
// (src, or page for a clip).
func (d *Descriptor) HostFP() string {
	return HostFP(d.FP, Site(d.Host()))
}

// Secure reports whether the origin is fetched over https.
func (d *Descriptor) Secure() bool {
	return strings.HasPrefix(d.Origin(), "https://")
}

// fmtRe is a clip's format_id. "+" (a format merged from separate tracks) is
// refused: clips here are single files.
var fmtRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

type check struct {
	ok    bool
	field string
}

// Verify checks that d is a valid descriptor stored under id. The error names
// the first failed field and never its value.
func Verify(id string, d *Descriptor) error {
	ext := Ext(d.Type)
	cs := []check{
		{d.V == 1, "v"},
		{d.K == KindDirect || d.K == KindClip, "k"},
	}
	if d.K == KindClip {
		norm, err := Normalize(d.Page)
		cs = append(cs,
			check{d.Src == "", "src"},
			check{ValidPlat(d.Plat), "plat"},
			check{keyOK(d.Key), "key"},
			check{0 <= d.Item && d.Item < MaxClipItems, "item"},
			check{err == nil && norm == d.Page && strings.HasPrefix(d.Page, "https://"), "page"},
			check{fmtRe.MatchString(d.Fmt), "fmt"},
			check{d.SK == ClipKey(d.Plat, d.Key, d.Item), "sk"},
		)
	} else {
		norm, err := Normalize(d.Src)
		cs = append(cs,
			check{d.Plat == "", "plat"},
			check{d.Key == "", "key"},
			check{d.Item == 0, "item"},
			check{d.Page == "", "page"},
			check{d.Fmt == "", "fmt"},
			check{d.Desc == "", "desc"},
			check{err == nil && norm == d.Src, "src"},
			check{d.SK == SourceKey(d.Src), "sk"},
		)
	}
	cs = append(cs,
		check{d.Size > 0, "size"},
		check{ext != "", "type"},
		check{nameOK(d.Name, ext), "name"},
		check{Validator(d.ETag, d.MTime) != "", "validator"},
		check{lowerHex(d.FP, 64), "fp"},
		check{d.CC == nil || d.CC.MaxAge >= 0, "cc"},
		check{descOK(d.Desc), "desc"},
		check{id == d.ID(), "id"},
	)
	for _, c := range cs {
		if !c.ok {
			return fmt.Errorf("%w: %s", ErrInvalid, c.field)
		}
	}
	return nil
}

// keyOK: a clip's key is 1–128 bytes of printable ASCII without space ("/" is
// allowed).
func keyOK(key string) bool {
	if key == "" || len(key) > 128 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// hidden: control characters, format characters (Cf: bidi overrides such as
// U+202E, which make "a<U+202E>exe.mp4" display as "a4pm.exe"; zero-width
// U+200B) and line and paragraph separators (Zl, Zp).
func hidden(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

// nameOK: 1–255 bytes of UTF-8, no path separators and nothing hidden; ends
// with "."+ext and has something before it. The name source (m2t mediaName)
// strips these before the descriptor is built, so an honest file never hits
// this refusal.
func nameOK(name, ext string) bool {
	suffix := "." + ext
	bad := func(r rune) bool { return r == '/' || r == '\\' || hidden(r) }
	return len(name) <= 255 && utf8.ValidString(name) && !strings.ContainsFunc(name, bad) &&
		strings.HasSuffix(name, suffix) && len(name) > len(suffix)
}

// descOK: at most 300 runes of UTF-8 with nothing hidden but '\n' (NUL is a
// control character). The resolver has to drop the rest from a post's
// description before it builds the descriptor, or its own Verify answers
// broken.
func descOK(desc string) bool {
	return utf8.ValidString(desc) && utf8.RuneCountInString(desc) <= 300 &&
		!strings.ContainsFunc(desc, func(r rune) bool { return r != '\n' && hidden(r) })
}
