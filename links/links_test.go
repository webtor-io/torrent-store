package links

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

const (
	srcA  = "https://files.example.org/a/b.mp4"
	skA   = "c9cd065276def0eacaaab5f8ad7ed19828f1fa53"
	etagA = `"5f3a"`
	sizeA = 734003200
	vkA   = "bd0574ba422fa463ccda569e01e5c88fc4fd1da0" // VersionKey(sizeA, etagA, "video/mp4")
	idA   = "a71016d62482c0c782e24a593496ed529479734e"
	fpABC = "53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a" // ContentFP(3, "abc", nil)
)

// ramp is n bytes i % 251: the data of fpVectors.
func ramp(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// fpVectors are the source of truth for the copies of the fp layout: m2t keeps
// its own, and its TestKeysVector and link-seeder's twin check these three.
// One head only, a tail shorter than an edge, two full edges.
var fpVectors = []struct {
	size int
	want string
}{
	{10, "b916db2b9de78bb96909fde0924f935dbdb23522287e773856fb6f7397bd1514"},
	{100000, "40f4ef14b0a95f8a6d4d5ba6669f05d191a7b5425f50dc12ff4751f61327f88c"},
	{200000, "ac8f496d20e77406f96afb3a55d6e3905b5fbde0dc6b5e86ee887407d42ac579"},
}

func TestKeysVector(t *testing.T) {
	for _, v := range fpVectors {
		d := ramp(v.size)
		head := d[:min(v.size, Edge)]
		tail := d[v.size-min(Edge, v.size-len(head)):]
		if got, err := ContentFP(int64(v.size), head, tail); err != nil || got != v.want {
			t.Errorf("ContentFP(ramp %d) = %s, %v; want %s", v.size, got, err, v.want)
		}
	}
	if got := SourceKey(srcA); got != skA {
		t.Errorf("SourceKey = %s, want %s", got, skA)
	}
	if got := VersionKey(sizeA, etagA, "video/mp4"); got != vkA {
		t.Errorf("VersionKey = %s, want %s", got, vkA)
	}
	if got := ID(skA, vkA); got != idA || !Is(got) {
		t.Errorf("ID = %s, want %s", got, idA)
	}
	if fp, err := ContentFP(3, []byte("abc"), nil); err != nil || fp != fpABC {
		t.Errorf("ContentFP = %s, %v; want %s", fp, err, fpABC)
	}
}

func TestHostFP(t *testing.T) {
	const want = "2ad5da85401e566703921916238c70cdb596565bb1bdd246a018ea1a6265fd7c" // sha256("wlfp-host\0" ‖ fpABC ‖ "example.org")
	if got := HostFP(fpABC, "example.org"); got != want {
		t.Errorf("HostFP = %s, want %s", got, want)
	}
	if got := descA().HostFP(); got != want {
		t.Errorf("descA().HostFP() = %s, want %s", got, want)
	}
	if HostFP(fpABC, "example.net") == want {
		t.Error("another site gives the same fph")
	}
}

// Vectors A and B of a clip: a strong ETag; a Last-Modified, item 2 and a key
// with "/".
const (
	pageA    = "https://video.example.org/p/abc123"
	skClipA  = "8807970d6046f5f17e315c31eb29343685980bb2"
	vkClipA  = "d1c44ab4826d075a18130ea6e1dc42811f874c8a"
	idClipA  = "a71016d62482a5939f139a2e6119b74b34ee2998"
	skClipB  = "d1ae0d4a65da7773fd800cb220678c55093d333d"
	vkClipB  = "d5147cc1bf2fd645f81bace91c4996b3e1a57b2c"
	idClipB  = "a71016d6248214a26415ee5f83954927482b2d92"
	fphClipA = "2ad5da85401e566703921916238c70cdb596565bb1bdd246a018ea1a6265fd7c" // the same as TestHostFP's: site example.org
	fphClipB = "37c7b2c6f5195bd9b0cb9a831f5959b2c27d716186032dfc6d8bedcd3e26fabf" // site example.net
)

// TestClipKeyVector is the source of truth for link-seeder's twin test of the
// same name, as TestKeysVector is for the keys of a file.
func TestClipKeyVector(t *testing.T) {
	for _, v := range []struct {
		plat, key             string
		item                  int
		size                  int64
		validator, fmt        string
		sk, vk, id, site, fph string
	}{
		{"example", "abc123", 0, 12582912, `"5f3a"`, "http-720p", skClipA, vkClipA, idClipA, "example.org", fphClipA},
		{"example", "c1/42", 2, 734003, "Tue, 03 Nov 2026 10:00:00 GMT", "hd", skClipB, vkClipB, idClipB, "example.net", fphClipB},
	} {
		if got := ClipKey(v.plat, v.key, v.item); got != v.sk {
			t.Errorf("ClipKey(%s, %s, %d) = %s, want %s", v.plat, v.key, v.item, got, v.sk)
		}
		if got := VersionKey(v.size, v.validator, v.fmt); got != v.vk {
			t.Errorf("VersionKey(%d, %s, %s) = %s, want %s", v.size, v.validator, v.fmt, got, v.vk)
		}
		if got := ID(v.sk, v.vk); got != v.id || !Is(got) {
			t.Errorf("ID = %s, want %s", got, v.id)
		}
		if got := HostFP(fpABC, v.site); got != v.fph {
			t.Errorf("HostFP(fpABC, %s) = %s, want %s", v.site, got, v.fph)
		}
	}
	if ClipKey("example", "abc123", 0) == SourceKey(pageA) {
		t.Error("a clip and the address of its page share a source key")
	}
}

func TestValidPlat(t *testing.T) {
	for _, s := range []string{"example", "a", "0x", "a-b", strings.Repeat("a", 32)} {
		if !ValidPlat(s) {
			t.Errorf("ValidPlat(%q) = false", s)
		}
	}
	for _, s := range []string{"", "-a", "Example", "a_b", "a.b", "é", strings.Repeat("a", 33)} {
		if ValidPlat(s) {
			t.Errorf("ValidPlat(%q) = true", s)
		}
	}
}

// normalizeCases: input → output; an empty output means the input is already
// normal and comes back as is.
var normalizeCases = []struct{ name, in, want string }{
	{"scheme and host case", "HTTPS://Files.Example.ORG/a/b.mp4", srcA},
	{"default port", "https://files.example.org:443/a/b.mp4", srcA},
	{"http default port", "http://files.example.org:80/a/b.mp4", "http://files.example.org/a/b.mp4"},
	{"empty port", "https://files.example.org:/a/b.mp4", srcA},
	{"other port kept", "https://files.example.org:8443/a/b.mp4", ""},
	{"fragment", "https://files.example.org/a/b.mp4#t=10", srcA},
	{"dot segments", "https://files.example.org/a/./x/../b.mp4", srcA},
	{"encoded dots", "https://files.example.org/a/x/%2E%2E/b.mp4", srcA},
	{"unreserved decoded", "https://files.example.org/%7eu/b%2Dc.mp4", "https://files.example.org/~u/b-c.mp4"},
	{"reserved kept, upper hex", "https://files.example.org/a%2fb/c.mp4", "https://files.example.org/a%2Fb/c.mp4"},
	{"space", "https://files.example.org/a b.mp4", "https://files.example.org/a%20b.mp4"},
	{"query pct", "https://files.example.org/b.mp4?x=%7e&y=%2f", "https://files.example.org/b.mp4?x=~&y=%2F"},
	{"path case kept", "https://files.example.org/A/B.MP4", ""},
	{"param order kept", "https://files.example.org/b.mp4?b=2&a=1", ""},
	{"empty query kept", "https://files.example.org/b.mp4?", ""},
	{"trailing slash kept", "https://files.example.org/a/", ""},
	{"empty segment kept", "https://files.example.org/a//b.mp4", ""},
	{"www kept", "https://www.example.org/b.mp4", ""},
	{"http kept", "http://files.example.org/a/b.mp4", ""},
	{"ipv6 default port", "https://[2001:db8::1]:443/b.mp4", "https://[2001:db8::1]/b.mp4"},
	{"as pasted", "  https://files.example.org/a/b.mp4\n", srcA},
	// Raw bytes a URI cannot carry are escaped in the query; kept raw, they
	// break idempotence (both found by fuzzing it): a space left last once the
	// fragment is cut, a lone % before an escape of a hex digit.
	{"raw space in query", "https://files.example.org/b.mp4?x= y #t", "https://files.example.org/b.mp4?x=%20y%20"},
	{"raw utf-8 in query", "https://files.example.org/b.mp4?q=ф|", "https://files.example.org/b.mp4?q=%D1%84%7C"},
	{"lone % in query", "https://files.example.org/b.mp4?d=50%&e=%%370", "https://files.example.org/b.mp4?d=50%25&e=%2570"},
	// W2-19: ASCII hosts net/http fetches stay as they are; IDNA runs only on
	// a host with a byte >= 0x80, as net/http does; one trailing dot goes.
	{"underscore host", "http://my_host.example.org/a.mp4", ""},
	{"double hyphen host", "http://ab--cd.example.org/a.mp4", ""},
	{"leading hyphen host", "http://-a.example.org/a.mp4", ""},
	{"fullwidth host", "http://\uff25\uff38\uff21\uff2d\uff30\uff2c\uff25.org/a.mp4", "http://example.org/a.mp4"},
	{"unicode host", "http://ex\u00e4mple.org/a", "http://xn--exmple-cua.org/a"},
	{"trailing dot", "http://EXAMPLE.org./a.mp4", "http://example.org/a.mp4"},
	{"trailing dot, unicode", "http://ex\u00e4mple.org./a", "http://xn--exmple-cua.org/a"},
	{"trailing dot, port", "http://example.org.:8080/a.mp4", "http://example.org:8080/a.mp4"},
	{"raw path keeps %2F", "http://example.org/a%2Fb/c d.mp4", "http://example.org/a%2Fb/c%20d.mp4"},
	{"raw path keeps %2F, unicode", "http://example.org/a%2Fb/\u00fc.mp4", "http://example.org/a%2Fb/%C3%BC.mp4"},
	{"port leading zeros, default", "http://example.org:0080/a.mp4", "http://example.org/a.mp4"},
	{"port leading zeros, https default", "https://example.org:00443/a.mp4", "https://example.org/a.mp4"},
	{"port leading zeros", "http://example.org:08080/a.mp4", "http://example.org:8080/a.mp4"},
}

func TestNormalize(t *testing.T) {
	for _, c := range normalizeCases {
		t.Run(c.name, func(t *testing.T) {
			want := c.want
			if want == "" {
				want = c.in
			}
			if got, err := Normalize(c.in); err != nil || got != want {
				t.Errorf("Normalize(%q) = %q, %v; want %q", c.in, got, err, want)
			}
		})
	}
	// The same address with another host case is the same ID.
	if n, err := Normalize("https://FILES.example.org/a/b.mp4"); err != nil || SourceKey(n) != skA {
		t.Errorf("SourceKey(Normalize(upper host)) = %s, %v; want %s", SourceKey(n), err, skA)
	}
}

func TestNormalizeRefuses(t *testing.T) {
	const base = "https://files.example.org/b.mp4"
	for _, c := range []struct {
		name, in string
		want     error
	}{
		{"ftp", "ftp://files.example.org/b.mp4", ErrAddress},
		{"no host", "https:///b.mp4", ErrAddress},
		{"port only", "https://:443/b.mp4", ErrAddress},
		{"space in host", "https://files.example.org%C2%A0/b.mp4", ErrAddress},
		{"ipv6 zone", "https://[fe80::1%25eth0]/b.mp4", ErrAddress},
		{"relative", "/b.mp4", ErrAddress},
		{"userinfo", "https://u:p@files.example.org/b.mp4", ErrSigned},
		{"user only", "https://u@files.example.org/b.mp4", ErrSigned},
		{"X-Amz-*", base + "?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=c&X-Amz-Date=20261201T000000Z&X-Amz-Expires=600&X-Amz-SignedHeaders=host&X-Amz-Signature=00", ErrSigned},
		{"Signature + Key-Pair-Id", base + "?Expires=1&Signature=s&Key-Pair-Id=k", ErrSigned},
		{"signature only", base + "?Signature=s", ErrSigned},
		{"key-pair-id only", base + "?Key-Pair-Id=k", ErrSigned},
		{"X-Goog-*", base + "?X-Goog-Algorithm=GOOG4-RSA-SHA256&X-Goog-Credential=c&X-Goog-Date=d&X-Goog-Expires=600&X-Goog-SignedHeaders=host&X-Goog-Signature=00", ErrSigned},
		{"sv … sig", base + "?sv=2026-01-01&sr=b&sp=r&se=2026-12-31&sig=s", ErrSigned},
		{"hdnts", base + "?hdnts=st=1~exp=2~acl=/*~hmac=00", ErrSigned},
		{"hdnea", base + "?hdnea=exp=2~acl=/*~hmac=00", ErrSigned},
		{"token + expires", base + "?token=t&expires=1", ErrSigned},
		{"ex is hm", base + "?ex=1&is=2&hm=3", ErrSigned},
		{"own token", base + "?token=t", ErrSigned},
		{"sig", base + "?sig=s", ErrSigned},
		{"key", base + "?key=k", ErrSigned},
		{"auth", base + "?auth=a", ErrSigned},
		{"expires", base + "?expires=1", ErrSigned},
		{"upper case", base + "?TOKEN=t", ErrSigned},
		{"semicolon", base + "?a=1;sig=s", ErrSigned},
		{"escaped name", base + "?%73ig=s", ErrSigned},
		{"access_token", base + "?access_token=t", ErrSigned},
		{"secret_token", base + "?secret_token=t", ErrSigned},
		{"api-key", base + "?api-key=k", ErrSigned},
		{"api_key", base + "?api_key=k", ErrSigned},
		{"apikey", base + "?APIKEY=k", ErrSigned},
		{"idna refuses", "http://ex\u00e4mple\u2488.org/a.mp4", ErrAddress},
		{"only a dot", "http://./a.mp4", ErrAddress},
		{"two trailing dots", "http://example.org../a.mp4", ErrAddress},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := Normalize(c.in)
			if !errors.Is(err, c.want) {
				t.Fatalf("Normalize(%q) = %q, %v; want %v", c.in, got, err, c.want)
			}
			if msg := err.Error(); strings.Contains(msg, "files.example.org") || strings.Contains(msg, "/b.mp4") {
				t.Errorf("error text carries the address: %q", msg)
			}
		})
	}
	for _, q := range []string{"?se=2026", "?hm=1", "?ex=1", "?keys=1", "?signature_size=1"} {
		if got, err := Normalize(base + q); err != nil || got != base+q {
			t.Errorf("Normalize(%q) = %q, %v; want it as is", base+q, got, err)
		}
	}
}

func TestNormalizeIdempotent(t *testing.T) {
	ins := []string{
		"https://files.example.org/%25/a.mp4",
		"https://files.example.org/a/%2E/b.mp4",
		"https://files.example.org/a%2Fb/%2E%2E/c.mp4",
		"https://[2001:db8::1]:8443/b.mp4?",
	}
	for _, c := range normalizeCases {
		ins = append(ins, c.in)
	}
	for _, in := range ins {
		once, err := Normalize(in)
		if err != nil {
			t.Errorf("Normalize(%q): %v", in, err)
			continue
		}
		if twice, err := Normalize(once); err != nil || twice != once {
			t.Errorf("Normalize(%q) = %q, %v; want %q", once, twice, err, once)
		}
	}
}

// FuzzNormalize: a normalized address is a fixed point of Normalize. Run it
// with go test -fuzz=FuzzNormalize ./links.
func FuzzNormalize(f *testing.F) {
	for _, c := range normalizeCases {
		f.Add(c.in)
	}
	f.Fuzz(func(t *testing.T, in string) {
		once, err := Normalize(in)
		if err != nil {
			return
		}
		if twice, err := Normalize(once); err != nil || twice != once {
			t.Errorf("Normalize(%q) = %q; Normalize of that = %q, %v", in, once, twice, err)
		}
	})
}

func TestIs(t *testing.T) {
	if !Is(idA) {
		t.Errorf("Is(%s) = false", idA)
	}
	for _, id := range []string{
		strings.ToUpper(idA),
		idA[:39],
		idA + "0",
		"9c5db5752b7c" + idA[12:],
		strings.Repeat("0", 40),
		idA[:39] + "g",
	} {
		if Is(id) {
			t.Errorf("Is(%s) = true", id)
		}
	}
}

func TestValidatorAndVersion(t *testing.T) {
	if !Strong(etagA) || Strong(`W/"5f3a"`) || Strong("") {
		t.Error("Strong: want true for a strong etag only")
	}
	const mtime = "Tue, 03 Nov 2026 10:00:00 GMT"
	if got := Validator(`W/"5f3a"`, mtime); got != mtime {
		t.Errorf("Validator(weak, mtime) = %q, want mtime", got)
	}
	if got := Validator(etagA, mtime); got != etagA {
		t.Errorf("Validator(strong, mtime) = %q, want etag", got)
	}
	if got := Validator("", ""); got != "" {
		t.Errorf("Validator(none) = %q, want empty", got)
	}
	for name, vk := range map[string]string{
		"etag": VersionKey(sizeA, `"5f3b"`, "video/mp4"),
		"size": VersionKey(sizeA+1, etagA, "video/mp4"),
		"type": VersionKey(sizeA, etagA, "video/x-matroska"),
	} {
		if ID(skA, vk) == idA {
			t.Errorf("another %s gives the same ID", name)
		}
	}
}

func TestExt(t *testing.T) {
	for typ, ext := range map[string]string{
		"video/mp4":        "mp4",
		"video/x-matroska": "mkv",
		"audio/mpeg":       "mp3",
		"audio/x-ms-wma":   "wma",
	} {
		if got := Ext(typ); got != ext {
			t.Errorf("Ext(%s) = %q, want %q", typ, got, ext)
		}
	}
	// copy by W2-11 of m2t's mediaTypes (links-media-backend plan, Task 1):
	// every type m2t sends must have the same extension here, or Verify
	// refuses m2t's descriptors.
	for typ, ext := range map[string]string{
		"video/mp4": "mp4", "video/webm": "webm", "video/x-matroska": "mkv",
		"video/quicktime": "mov", "video/x-msvideo": "avi", "video/mp2t": "ts",
		"video/x-m4v": "m4v", "audio/mpeg": "mp3", "audio/wav": "wav",
		"audio/ogg": "ogg", "audio/flac": "flac", "audio/mp4": "m4a",
		"audio/aac": "aac", "audio/opus": "opus", "audio/x-matroska": "mka",
		"audio/x-ms-wma": "wma",
	} {
		if got := Ext(typ); got != ext {
			t.Errorf("m2t type %s: Ext = %q, want %q", typ, got, ext)
		}
	}
	for _, typ := range []string{"application/zip", "Video/MP4", "video/mp4; codecs=x", "text/html", ""} {
		if got := Ext(typ); got != "" {
			t.Errorf("Ext(%q) = %q, want none", typ, got)
		}
	}
}

func TestContentFPEdges(t *testing.T) {
	big := ramp(200 << 10)
	if _, err := ContentFP(200<<10, big[:Edge], big[len(big)-Edge:]); err != nil {
		t.Errorf("two full edges: %v", err)
	}
	small := ramp(100 << 10)
	size := int64(len(small))
	want := sha256.Sum256(append(binary.BigEndian.AppendUint64([]byte("wlfp1"), uint64(size)), small...))
	if got, err := ContentFP(size, small[:Edge], small[Edge:]); err != nil || got != hex.EncodeToString(want[:]) {
		t.Errorf("file under two edges = %s, %v; want the whole file once", got, err)
	}
	if _, err := ContentFP(size, small[:Edge], small[len(small)-Edge:]); err == nil {
		t.Error("overlapping tail: want an error")
	}
	if _, err := ContentFP(200<<10, big[:Edge/2], big[len(big)-Edge:]); err == nil {
		t.Error("short head: want an error")
	}
	if _, err := ContentFP(0, nil, nil); err == nil {
		t.Error("empty file: want an error")
	}
}
