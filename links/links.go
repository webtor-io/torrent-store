// Package links is the one formula for link resources: the normalized address,
// the source and version keys, the link ID, the content fingerprint and the
// canonical descriptor stored under the ID.
//
// rest-api builds descriptors with it, torrent-store verifies them, link-seeder
// and web-ui recompute IDs from them. Every party must get the same bytes from
// the same address: a copy of the formula that drifts by one byte gives IDs
// nobody stored, and reads of them answer 404. So the formula lives here once
// and the others import this package.
//
// The one exception is m2t, which keeps its own copy of the media type table
// and of the fp layout instead of importing this module (its go.mod would pull
// shared dependencies past its anacrolix fork). TestKeysVector here is the
// source of truth for the vectors its copy is checked against, and for
// link-seeder's twin test of the same name.
package links

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

const (
	// Prefix starts every link ID, so a link is never taken for an infohash.
	Prefix = "a71016d62482"
	// KindDirect is a descriptor of a file served by its address as is.
	KindDirect = "direct"
	// KindClip is a descriptor of a clip of a platform's post, read through
	// link-resolver's locator.
	KindClip = "clip"
	// MaxClipItems is the most entries of a set offered to pick from; a set of
	// more is a list, not a post.
	MaxClipItems = 20
	// Edge is how many bytes of each end of a file go into its fp.
	Edge = 64 << 10
	// MaxDescriptor is the largest descriptor accepted.
	MaxDescriptor = 8 << 10
)

// Error texts never carry the address: it may hold a secret.
var (
	ErrAddress = errors.New("links: not an http(s) address with a host")
	ErrSigned  = errors.New("links: the address carries credentials or a signature")
	ErrInvalid = errors.New("links: invalid descriptor")
)

// signParams are query parameter names (lower case) that mark a signed or
// tokenized address: sharing it would share someone's access.
var signParams = map[string]bool{
	"x-amz-signature": true, "x-goog-signature": true, "signature": true,
	"key-pair-id": true, "sig": true, "hdnts": true, "hdnea": true,
	"token": true, "expires": true, "key": true, "auth": true,
	"access_token": true, "secret_token": true, "api-key": true, "api_key": true, "apikey": true,
}

// Normalize returns the canonical form of an http(s) address: lower-case
// scheme and host, a non-ASCII host in IDNA (ASCII) form, no trailing dot on
// the host, no default or empty port, a port without leading zeros, no
// fragment, %XX normalized and dot segments removed. The path case, www., the
// scheme, a trailing slash, an empty query and the order of parameters stay as
// they are.
func Normalize(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	// u.Host comes %-decoded. A Unicode space (no name has one) would be
	// trimmed by the next Normalize, and an IPv6 zone ("%25eth0", a local
	// interface) comes out as a raw "%" the next url.Parse refuses.
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Hostname() == "" ||
		strings.ContainsFunc(u.Host, func(r rune) bool { return r == '%' || unicode.IsSpace(r) }) {
		return "", ErrAddress
	}
	if u.User != nil || signed(u.RawQuery) {
		return "", ErrSigned
	}
	host := "[" + strings.ToLower(u.Hostname()) + "]"
	if !strings.HasPrefix(u.Host, "[") {
		if host, err = asciiHost(u.Hostname()); err != nil || host == "" || strings.HasSuffix(host, ".") {
			return "", ErrAddress
		}
	}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil {
			return "", ErrAddress
		}
		if !(n == 80 && u.Scheme == "http" || n == 443 && u.Scheme == "https") {
			host += ":" + strconv.FormatUint(n, 10)
		}
	}
	s := u.Scheme + "://" + host + removeDots(pct(rawPath(raw)))
	if u.RawQuery != "" || u.ForceQuery {
		s += "?" + pct(u.RawQuery)
	}
	return s, nil
}

// rawPath is the path of a parsed absolute address as written, cut the way
// url.Parse cuts it: the fragment, then the query, then the authority up to
// the first "/". Not u.EscapedPath: it drops RawPath when the path has a raw
// space or non-ASCII byte and re-escapes the decoded path, so %2F became "/".
func rawPath(raw string) string {
	raw, _, _ = strings.Cut(raw, "#")
	raw, _, _ = strings.Cut(raw, "?")
	_, rest, _ := strings.Cut(raw, "//")
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[i:]
	}
	return ""
}

// asciiHost is a host name (no port, not an IP literal in brackets) as net/http
// dials it, without one trailing dot. Like net/http, it runs IDNA (UTS-46
// lookup) only on a host with a byte >= 0x80: IDNA refuses ASCII names such
// as my_host.example.org that net/http fetches. An ASCII host is lower-cased.
func asciiHost(h string) (string, error) {
	if !strings.ContainsFunc(h, func(r rune) bool { return r >= utf8.RuneSelf }) {
		h = strings.ToLower(h)
	} else if a, err := idna.Lookup.ToASCII(h); err != nil {
		return "", err
	} else {
		h = a
	}
	return strings.TrimSuffix(h, "."), nil
}

// signed splits the query by hand: url.ParseQuery silently drops a pair with
// ";", so "?a=1;sig=x" would pass it.
func signed(rawQuery string) bool {
	var hm, ex bool
	for _, p := range strings.FieldsFunc(rawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		name, _, _ := strings.Cut(p, "=")
		if n, err := url.QueryUnescape(name); err == nil {
			name = n
		}
		name = strings.ToLower(name)
		hm = hm || name == "hm"
		ex = ex || name == "ex"
		if signParams[name] {
			return true
		}
	}
	return hm && ex
}

// pct decodes %XX of unreserved characters and writes the other %XX in upper
// case. Bytes a URI cannot carry raw are escaped: space, non-ASCII,
// `"<>\^{|} and a % that starts no escape. The raw path and query may have
// them. Kept raw, they break idempotence: a space
// left last once the fragment is cut is trimmed by the next Normalize, and in
// "%%370" the decoded "7" makes a new escape, "%70".
func pct(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '%' && i+2 < len(s) {
			if d, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				if unreserved(byte(d)) {
					b.WriteByte(byte(d))
				} else {
					b.WriteString(strings.ToUpper(s[i : i+3]))
				}
				i += 2
				continue
			}
		}
		if c <= ' ' || c >= 0x7f || strings.IndexByte("%\"<>\\^`{|}", c) >= 0 {
			fmt.Fprintf(&b, "%%%02X", c)
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func unreserved(c byte) bool {
	return 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// removeDots is remove_dot_segments of RFC 3986 §5.2.4. Not path.Clean: that
// one also merges "//" and drops a trailing "/".
func removeDots(in string) string {
	out := ""
	up := func() { out = out[:max(strings.LastIndexByte(out, '/'), 0)] }
	for in != "" {
		switch {
		case strings.HasPrefix(in, "../"):
			in = in[3:]
		case strings.HasPrefix(in, "./"), strings.HasPrefix(in, "/./"):
			in = in[2:]
		case in == "/.":
			in = "/"
		case strings.HasPrefix(in, "/../"):
			in = in[3:]
			up()
		case in == "/..":
			in = "/"
			up()
		case in == "." || in == "..":
			in = ""
		default:
			i := strings.IndexByte(in[1:], '/') + 1
			if i == 0 {
				i = len(in)
			}
			out += in[:i]
			in = in[i:]
		}
	}
	return out
}

// SourceKey is the key of an address; norm is the output of Normalize.
func SourceKey(norm string) string {
	h := sha1.Sum([]byte("u1\x00" + norm))
	return hex.EncodeToString(h[:])
}

// ClipKey is the source key of a clip: sha1("p1\0" ‖ plat ‖ "\0" ‖ key ‖ "\0" ‖ item).
// The host is not in it, so the post pasted from any site of the platform is
// one link.
func ClipKey(plat, key string, item int) string {
	h := sha1.Sum([]byte("p1\x00" + plat + "\x00" + key + "\x00" + strconv.Itoa(item)))
	return hex.EncodeToString(h[:])
}

var platRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ValidPlat reports whether name is a platform name: ^[a-z0-9][a-z0-9-]{0,31}$.
func ValidPlat(name string) bool {
	return platRe.MatchString(name)
}

// Site is the registrable domain (eTLD+1) of host, lower case, a non-ASCII
// host in IDNA form (asciiHost), without one trailing dot. A host IDNA refuses
// stays itself in lower case. An IP, a public suffix itself or a name like
// localhost has no eTLD+1 and is its own site.
func Site(host string) string {
	h, err := asciiHost(host)
	if err != nil {
		h = strings.TrimSuffix(strings.ToLower(host), ".")
	}
	if s, err := publicsuffix.EffectiveTLDPlusOne(h); err == nil {
		return s
	}
	return h
}

// HostFP is fph, the content fingerprint fp (64 hex) bound to site (Site of the
// source host): a ban of it closes that content on every address of the site
// and on no other site.
func HostFP(fp, site string) string {
	h := sha256.Sum256([]byte("wlfp-host\x00" + fp + site))
	return hex.EncodeToString(h[:])
}

// Strong reports whether etag is a strong validator.
func Strong(etag string) bool {
	return etag != "" && !strings.HasPrefix(etag, "W/")
}

// Validator is the strong etag, else mtime; "" means the source gives no
// validator and the file cannot be read by ranges safely.
func Validator(etag, mtime string) string {
	if Strong(etag) {
		return etag
	}
	return mtime
}

// VersionKey is the key of one version of the file behind an address.
func VersionKey(size int64, validator, mediaType string) string {
	h := sha1.Sum([]byte(strconv.FormatInt(size, 10) + "\x00" + validator + "\x00" + mediaType))
	return hex.EncodeToString(h[:])
}

// ID is the link ID of a source key and a version key, both hex.
func ID(sk, vk string) string {
	h := sha256.Sum256([]byte("link\x00" + sk + "\x00" + vk))
	return Prefix + hex.EncodeToString(h[:])[:28]
}

// Is reports whether id is a link ID.
func Is(id string) bool {
	return lowerHex(id, 40) && strings.HasPrefix(id, Prefix)
}

func lowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !('0' <= s[i] && s[i] <= '9' || 'a' <= s[i] && s[i] <= 'f') {
			return false
		}
	}
	return true
}

// exts are the media types rest-api plays, with the extension a link's name
// must end with. m2t keeps a copy of a subset (see the package comment).
var exts = map[string]string{
	"video/mp4": "mp4", "video/x-matroska": "mkv", "video/webm": "webm",
	"video/x-msvideo": "avi", "video/quicktime": "mov", "video/mp2t": "ts",
	"video/x-m4v": "m4v", "audio/mpeg": "mp3", "audio/mp4": "m4a",
	"audio/x-m4a": "m4a", "audio/aac": "aac", "audio/ogg": "ogg",
	"audio/opus": "opus", "audio/flac": "flac", "audio/x-flac": "flac",
	"audio/wav": "wav", "audio/x-wav": "wav", "audio/x-matroska": "mka",
	"audio/x-ms-wma": "wma",
}

// Ext is the extension (no dot) of an exact lower-case media type without
// parameters; "" means not a media type links serve.
func Ext(mediaType string) string {
	return exts[mediaType]
}

// ContentFP is the content fingerprint of a file: sha256 of "wlfp1", the size
// as 8 bytes big-endian, the first min(size, Edge) bytes and the last
// min(Edge, size-len(head)) bytes. Ends never overlap, so a file under two
// edges goes in whole, once.
func ContentFP(size int64, head, tail []byte) (string, error) {
	if size <= 0 || int64(len(head)) != min(size, Edge) || int64(len(tail)) != min(Edge, size-int64(len(head))) {
		return "", errors.New("links: the edges do not match the size")
	}
	h := sha256.New()
	h.Write(binary.BigEndian.AppendUint64([]byte("wlfp1"), uint64(size)))
	h.Write(head)
	h.Write(tail)
	return hex.EncodeToString(h.Sum(nil)), nil
}
