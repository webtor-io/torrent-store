package links

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func descA() *Descriptor {
	return &Descriptor{V: 1, K: KindDirect, SK: skA, Src: srcA, Size: sizeA, Type: "video/mp4", Name: "b.mp4",
		ETag: etagA, MTime: "Tue, 03 Nov 2026 10:00:00 GMT", FP: fpABC}
}

const canonA = `{"v":1,"k":"direct","sk":"c9cd065276def0eacaaab5f8ad7ed19828f1fa53","src":"https://files.example.org/a/b.mp4","size":734003200,"type":"video/mp4","name":"b.mp4","etag":"\"5f3a\"","mtime":"Tue, 03 Nov 2026 10:00:00 GMT","fp":"53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a"}`

func encode(t *testing.T, d *Descriptor) []byte {
	t.Helper()
	b, err := Encode(d)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return b
}

func TestEncodeCanonical(t *testing.T) {
	if b := encode(t, descA()); string(b) != canonA {
		t.Errorf("Encode =\n%s\nwant\n%s", b, canonA)
	}
	d, err := Parse([]byte(canonA))
	if err != nil || !reflect.DeepEqual(d, descA()) {
		t.Errorf("Parse(canonA) = %+v, %v", d, err)
	}
	a := descA()
	if a.ID() != idA || a.Host() != "files.example.org" || !a.Secure() {
		t.Errorf("ID, Host, Secure = %s, %s, %v", a.ID(), a.Host(), a.Secure())
	}
	a.CC = &CacheControl{NoStore: true, MaxAge: 600}
	if b := encode(t, a); !bytes.HasSuffix(b, []byte(`,"cc":{"nostore":true,"maxage":600}}`)) {
		t.Errorf("Encode with cc = %s", b)
	}
}

// esc is the JSON escape of r as text: a backslash, u and four hex digits.
func esc(r rune) string { return fmt.Sprintf(`\u%04x`, r) }

func TestEncodeKeepsTextAsIs(t *testing.T) {
	d := descA()
	d.Src = "https://files.example.org/a/b.mp4?a=1&b=2"
	d.Name = "Видео <&> \"q\" " + string(rune(0x2028)) + ".mp4"
	b := encode(t, d)
	for _, s := range []string{`?a=1&b=2`, `<&>`, esc(0x2028)} {
		if !bytes.Contains(b, []byte(s)) {
			t.Errorf("Encode = %s; want it to contain %s", b, s)
		}
	}
	for _, s := range []string{esc('&'), esc('<'), esc('>')} {
		if bytes.Contains(b, []byte(s)) {
			t.Errorf("Encode = %s; want no %s", b, s)
		}
	}
	p, err := Parse(b)
	if err != nil {
		t.Fatalf("Parse(Encode(d)): %v", err)
	}
	if again := encode(t, p); !bytes.Equal(again, b) {
		t.Errorf("Encode(Parse(b)) = %s, want %s", again, b)
	}
	m, _ := json.Marshal(d)
	if _, err := Parse(m); !errors.Is(err, ErrInvalid) {
		t.Errorf("Parse(json.Marshal(d)) = %v, want ErrInvalid", err)
	}
}

// sized returns the canonical descriptor A with a name padded to n bytes of
// encoding.
func sized(t *testing.T, n int) []byte {
	t.Helper()
	d := descA()
	d.Name = strings.Repeat("a", n-len(canonA)) + d.Name
	return encode(t, d)
}

func TestParseRefuses(t *testing.T) {
	for name, b := range map[string]string{
		"space after colon": strings.Replace(canonA, `"v":1`, `"v": 1`, 1),
		"unknown field":     canonA[:len(canonA)-1] + `,"x":1}`,
		"data after":        canonA + "{}",
		"v twice":           strings.Replace(canonA, `{"v":1,`, `{"v":1,"v":1,`, 1),
		"v and k swapped":   strings.Replace(canonA, `{"v":1,"k":"direct",`, `{"k":"direct","v":1,`, 1),
		"null":              "null",
		"over 8 KiB":        string(sized(t, MaxDescriptor+1)),
	} {
		if _, err := Parse([]byte(b)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Parse = %v, want ErrInvalid", name, err)
		}
	}
	if b := sized(t, MaxDescriptor); len(b) != MaxDescriptor {
		t.Fatalf("sized = %d bytes", len(b))
	} else if _, err := Parse(b); err != nil {
		t.Errorf("Parse(8 KiB) = %v, want it parsed", err)
	}
}

func TestVerify(t *testing.T) {
	if err := Verify(idA, descA()); err != nil {
		t.Fatalf("Verify(descA) = %v", err)
	}
	// Each row breaks one rule. The descriptor stays self-consistent
	// otherwise (SK follows Src, the ID follows SK and the version fields), so
	// the row fails on its own rule, which the error names.
	resrc := func(src string) func(*Descriptor) {
		return func(d *Descriptor) { d.Src, d.SK = src, SourceKey(src) }
	}
	for _, c := range []struct {
		name, field string
		mut         func(*Descriptor)
	}{
		{"foreign src", "sk", func(d *Descriptor) { d.Src = "https://files.example.org/a/c.mp4" }},
		{"src not normalized", "src", resrc("https://FILES.example.org/a/b.mp4")},
		{"src not an address", "src", resrc("ftp://files.example.org/a/b.mp4")},
		{"zip", "type", func(d *Descriptor) { d.Type, d.Name = "application/zip", "b.zip" }},
		{"ext mismatch", "name", func(d *Descriptor) { d.Name = "b.mkv" }},
		{"ext case", "name", func(d *Descriptor) { d.Name = "b.MP4" }},
		{"slash", "name", func(d *Descriptor) { d.Name = "a/b.mp4" }},
		{"backslash", "name", func(d *Descriptor) { d.Name = `a\b.mp4` }},
		{"nul", "name", func(d *Descriptor) { d.Name = "a\x00b.mp4" }},
		{"control", "name", func(d *Descriptor) { d.Name = "a\nb.mp4" }},
		{"c1 control", "name", func(d *Descriptor) { d.Name = "a\u0085b.mp4" }},
		{"bidi override", "name", func(d *Descriptor) { d.Name = "a\u202eexe.mp4" }},
		{"line separator", "name", func(d *Descriptor) { d.Name = "a\u2028b.mp4" }},
		{"paragraph separator", "name", func(d *Descriptor) { d.Name = "a\u2029b.mp4" }},
		{"zero width space", "name", func(d *Descriptor) { d.Name = "a\u200bb.mp4" }},
		{"only ext", "name", func(d *Descriptor) { d.Name = ".mp4" }},
		{"long", "name", func(d *Descriptor) { d.Name = strings.Repeat("a", 252) + ".mp4" }},
		{"not utf8", "name", func(d *Descriptor) { d.Name = "\xff.mp4" }},
		{"no validator", "validator", func(d *Descriptor) { d.ETag, d.MTime = "", "" }},
		{"weak only", "validator", func(d *Descriptor) { d.ETag, d.MTime = `W/"x"`, "" }},
		{"fp upper", "fp", func(d *Descriptor) { d.FP = strings.ToUpper(fpABC) }},
		{"fp short", "fp", func(d *Descriptor) { d.FP = fpABC[:63] }},
		{"size", "size", func(d *Descriptor) { d.Size = 0 }},
		{"version", "v", func(d *Descriptor) { d.V = 2 }},
		{"kind", "k", func(d *Descriptor) { d.K = "build" }},
		{"direct as clip", "src", func(d *Descriptor) { d.K = KindClip }},
		{"cc", "cc", func(d *Descriptor) { d.CC = &CacheControl{MaxAge: -1} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := descA()
			c.mut(d)
			err := Verify(d.ID(), d)
			if !errors.Is(err, ErrInvalid) || err.Error() != ErrInvalid.Error()+": "+c.field {
				t.Errorf("Verify = %v, want ErrInvalid on %s", err, c.field)
			}
		})
	}
	t.Run("other id", func(t *testing.T) {
		err := Verify(strings.Replace(idA, "c0", "c1", 1), descA())
		if !errors.Is(err, ErrInvalid) || err.Error() != ErrInvalid.Error()+": id" {
			t.Errorf("Verify = %v, want ErrInvalid on id", err)
		}
	})
	t.Run("longest name", func(t *testing.T) {
		d := descA()
		d.Name = strings.Repeat("a", 251) + ".mp4"
		if err := Verify(idA, d); err != nil {
			t.Errorf("Verify(255-byte name) = %v", err)
		}
	})
	t.Run("weak etag with mtime", func(t *testing.T) {
		d := descA()
		d.ETag = `W/"5f3a"`
		if err := Verify(d.ID(), d); err != nil || d.ID() == idA {
			t.Errorf("Verify = %v, ID = %s; want nil and an ID from mtime", err, d.ID())
		}
	})
}

// clipA and clipB are the descriptors of the clip vectors A and B
// (TestClipKeyVector).
func clipA() *Descriptor {
	return &Descriptor{V: 1, K: KindClip, SK: skClipA, Plat: "example", Key: "abc123", Page: pageA, Fmt: "http-720p",
		Size: 12582912, Type: "video/mp4", Name: "Launch.mp4", ETag: `"5f3a"`, FP: fpABC}
}

func clipB() *Descriptor {
	return &Descriptor{V: 1, K: KindClip, SK: skClipB, Plat: "example", Key: "c1/42", Item: 2, Page: "https://example.net/c1/42",
		Fmt: "hd", Size: 734003, Type: "video/mp4", Name: "c1 42.mp4", Desc: "a post", MTime: "Tue, 03 Nov 2026 10:00:00 GMT", FP: fpABC}
}

const canonClipA = `{"v":1,"k":"clip","sk":"8807970d6046f5f17e315c31eb29343685980bb2","plat":"example","key":"abc123","page":"https://video.example.org/p/abc123","fmt":"http-720p","size":12582912,"type":"video/mp4","name":"Launch.mp4","etag":"\"5f3a\"","fp":"53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a"}`
const canonClipB = `{"v":1,"k":"clip","sk":"d1ae0d4a65da7773fd800cb220678c55093d333d","plat":"example","key":"c1/42","item":2,"page":"https://example.net/c1/42","fmt":"hd","size":734003,"type":"video/mp4","name":"c1 42.mp4","desc":"a post","mtime":"Tue, 03 Nov 2026 10:00:00 GMT","fp":"53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a"}`

// invalidOn fails t unless err is ErrInvalid naming field and nothing else.
func invalidOn(t *testing.T, err error, field string) {
	t.Helper()
	if !errors.Is(err, ErrInvalid) || err.Error() != ErrInvalid.Error()+": "+field {
		t.Errorf("Verify = %v, want ErrInvalid on %s", err, field)
	}
}

func TestClipCanonical(t *testing.T) {
	for _, c := range []struct {
		d         *Descriptor
		canon, id string
	}{{clipA(), canonClipA, idClipA}, {clipB(), canonClipB, idClipB}} {
		if b := encode(t, c.d); string(b) != c.canon {
			t.Errorf("Encode =\n%s\nwant\n%s", b, c.canon)
		}
		if d, err := Parse([]byte(c.canon)); err != nil || !reflect.DeepEqual(d, c.d) {
			t.Errorf("Parse(%s) = %+v, %v", c.id, d, err)
		}
		if err := Verify(c.id, c.d); err != nil {
			t.Errorf("Verify(%s) = %v", c.id, err)
		}
	}
	// Bytes the store wrote before clips come back byte for byte.
	if d, err := Parse([]byte(canonA)); err != nil || string(encode(t, d)) != canonA {
		t.Errorf("Encode(Parse(canonA)) is not canonA: %v", err)
	}
	a := clipA()
	if a.Origin() != pageA || a.Host() != "video.example.org" || !a.Secure() || a.HostFP() != fphClipA ||
		a.VersionKey() != vkClipA || a.ID() != idClipA {
		t.Errorf("clipA: Origin, Host, Secure, HostFP, VersionKey, ID = %s, %s, %v, %s, %s, %s",
			a.Origin(), a.Host(), a.Secure(), a.HostFP(), a.VersionKey(), a.ID())
	}
	if d := descA(); d.Origin() != srcA || d.VersionKey() != vkA {
		t.Errorf("descA: Origin, VersionKey = %s, %s", d.Origin(), d.VersionKey())
	}
	// The host is not in the ID: the post on another site of the platform is
	// the same link, and its fph is of that site.
	a.Page = "https://example.net/p/abc123"
	if a.ID() != idClipA || a.HostFP() != HostFP(fpABC, "example.net") {
		t.Errorf("another site: ID, HostFP = %s, %s", a.ID(), a.HostFP())
	}
	// Item 0 is not written, so a written 0 is not canonical.
	b := strings.Replace(canonClipA, `"key":"abc123",`, `"key":"abc123","item":0,`, 1)
	if _, err := Parse([]byte(b)); !errors.Is(err, ErrInvalid) {
		t.Errorf("Parse(item 0) = %v, want ErrInvalid", err)
	}
}

func TestVerifyClip(t *testing.T) {
	// rekey rows recompute SK from the mutated plat, key and item, so the row
	// fails on its own field and not on sk.
	rekey := func(mut func(*Descriptor)) func(*Descriptor) {
		return func(d *Descriptor) { mut(d); d.SK = ClipKey(d.Plat, d.Key, d.Item) }
	}
	for _, c := range []struct {
		name, field string
		mut         func(*Descriptor)
	}{
		{"src set", "src", func(d *Descriptor) { d.Src = srcA }},
		{"plat case", "plat", rekey(func(d *Descriptor) { d.Plat = "Example" })},
		{"plat leading hyphen", "plat", rekey(func(d *Descriptor) { d.Plat = "-x" })},
		{"plat long", "plat", rekey(func(d *Descriptor) { d.Plat = strings.Repeat("a", 33) })},
		{"key empty", "key", rekey(func(d *Descriptor) { d.Key = "" })},
		{"key space", "key", rekey(func(d *Descriptor) { d.Key = "a b" })},
		{"key non-ascii", "key", rekey(func(d *Descriptor) { d.Key = "ключ" })},
		{"key del", "key", rekey(func(d *Descriptor) { d.Key = "a\x7fb" })},
		{"key long", "key", rekey(func(d *Descriptor) { d.Key = strings.Repeat("a", 129) })},
		{"item negative", "item", rekey(func(d *Descriptor) { d.Item = -1 })},
		{"item 20", "item", rekey(func(d *Descriptor) { d.Item = MaxClipItems })},
		{"page http", "page", func(d *Descriptor) { d.Page = "http://video.example.org/p/abc123" }},
		{"page not normal", "page", func(d *Descriptor) { d.Page = "https://VIDEO.example.org/p/abc123" }},
		{"page empty", "page", func(d *Descriptor) { d.Page = "" }},
		{"fmt plus", "fmt", func(d *Descriptor) { d.Fmt = "137+140" }},
		{"fmt empty", "fmt", func(d *Descriptor) { d.Fmt = "" }},
		{"fmt long", "fmt", func(d *Descriptor) { d.Fmt = strings.Repeat("a", 65) }},
		{"fmt slash", "fmt", func(d *Descriptor) { d.Fmt = "a/b" }},
		{"foreign sk", "sk", func(d *Descriptor) { d.SK = ClipKey("example", "abc124", 0) }},
		{"sk of the page", "sk", func(d *Descriptor) { d.SK = SourceKey(pageA) }},
		{"name ext", "name", func(d *Descriptor) { d.Name = "Launch.mkv" }},
		{"no validator", "validator", func(d *Descriptor) { d.ETag = "" }},
		{"desc nul", "desc", func(d *Descriptor) { d.Desc = "a\x00b" }},
		{"desc long", "desc", func(d *Descriptor) { d.Desc = strings.Repeat("я", 301) }},
		{"desc not utf8", "desc", func(d *Descriptor) { d.Desc = "\xff" }},
		{"desc bidi override", "desc", func(d *Descriptor) { d.Desc = "a\u202eb" }},
		{"desc zero width", "desc", func(d *Descriptor) { d.Desc = "a\u200bb" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := clipA()
			c.mut(d)
			invalidOn(t, Verify(d.ID(), d), c.field)
		})
	}
	for _, c := range []struct {
		name string
		mut  func(*Descriptor)
	}{
		{"key of 128 bytes with slashes", rekey(func(d *Descriptor) { d.Key = strings.Repeat("a/", 64) })},
		{"item 19", rekey(func(d *Descriptor) { d.Item = MaxClipItems - 1 })},
		{"desc of 300 runes", func(d *Descriptor) { d.Desc = strings.Repeat("я", 300) }},
		{"desc with a newline and slashes", func(d *Descriptor) { d.Desc = "line/1\nline\\2" }},
		{"fmt of 64 characters", func(d *Descriptor) { d.Fmt = strings.Repeat("Az09._:-", 8) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := clipA()
			c.mut(d)
			if err := Verify(d.ID(), d); err != nil {
				t.Errorf("Verify = %v", err)
			}
		})
	}
	t.Run("other id", func(t *testing.T) { invalidOn(t, Verify(idClipB, clipA()), "id") })
}

func TestVerifyDirectHasNoClipFields(t *testing.T) {
	for _, c := range []struct {
		field string
		mut   func(*Descriptor)
	}{
		{"plat", func(d *Descriptor) { d.Plat = "example" }},
		{"key", func(d *Descriptor) { d.Key = "k" }},
		{"item", func(d *Descriptor) { d.Item = 1 }},
		{"page", func(d *Descriptor) { d.Page = pageA }},
		{"fmt", func(d *Descriptor) { d.Fmt = "hd" }},
		{"desc", func(d *Descriptor) { d.Desc = "a" }},
	} {
		t.Run(c.field, func(t *testing.T) {
			d := descA()
			c.mut(d)
			invalidOn(t, Verify(d.ID(), d), c.field)
		})
	}
}
