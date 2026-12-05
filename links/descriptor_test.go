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
		{"kind", "k", func(d *Descriptor) { d.K = "clip" }},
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
