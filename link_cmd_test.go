package main

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/webtor-io/torrent-store/links"
	s "github.com/webtor-io/torrent-store/services"
	p "github.com/webtor-io/torrent-store/services/providers"
)

// memBucket is s.RecordObjects on a map that records every operation. Copy by
// W2-11 in spirit: package main cannot import services' test helpers.
type memBucket struct {
	mu   sync.Mutex
	objs map[string][]byte
	ops  []string
}

func (b *memBucket) GetObject(_ context.Context, k string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ops = append(b.ops, "get "+k)
	if v, ok := b.objs[k]; ok {
		return v, nil
	}
	return nil, s.ErrNotFound
}
func (b *memBucket) PutObject(_ context.Context, k string, v []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ops = append(b.ops, "put "+k)
	b.objs[k] = v
	return nil
}
func (b *memBucket) DeleteObject(_ context.Context, k string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ops = append(b.ops, "del "+k)
	delete(b.objs, k)
	return nil
}
func (b *memBucket) ListObjects(_ context.Context, prefix string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ops = append(b.ops, "list "+prefix)
	var ks []string
	for k := range b.objs {
		if strings.HasPrefix(k, prefix) {
			ks = append(ks, k)
		}
	}
	sort.Strings(ks)
	return ks, nil
}

type memCache struct{ deleted []string }

func (c *memCache) Delete(_ context.Context, k string) error {
	c.deleted = append(c.deleted, k)
	return nil
}

const (
	cmdSrc = "https://files.example.org/secret-path/b.mp4?k=secret-query"
	cmdFP  = "53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a"
)

// putLink stores a self-consistent descriptor of src with the given etag and
// its marker, and returns its id.
func putLink(t *testing.T, b *memBucket, src, etag string) (string, *links.Descriptor) {
	t.Helper()
	norm, err := links.Normalize(src)
	if err != nil {
		t.Fatal(err)
	}
	d := &links.Descriptor{V: 1, K: links.KindDirect, SK: links.SourceKey(norm), Src: norm, Size: 1000,
		Type: "video/mp4", Name: "b.mp4", ETag: etag, FP: cmdFP}
	return put(t, b, d), d
}

// putClip stores a self-consistent clip of plat "example" at page with key,
// fmt "http-720p", and its marker, and returns its id.
func putClip(t *testing.T, b *memBucket, page, key string) string {
	t.Helper()
	return put(t, b, &links.Descriptor{V: 1, K: links.KindClip, SK: links.ClipKey("example", key, 0), Plat: "example",
		Key: key, Page: page, Fmt: "http-720p", Size: 1000, Type: "video/mp4", Name: "b.mp4", Desc: "a post",
		ETag: `"v1"`, FP: cmdFP})
}

// put stores d and its marker and returns its id.
func put(t *testing.T, b *memBucket, d *links.Descriptor) string {
	t.Helper()
	raw, err := links.Encode(d)
	if err != nil {
		t.Fatal(err)
	}
	id := d.ID()
	b.objs[s.LinkKey(id)] = raw
	b.objs["link-src/"+d.SK+"/"+id] = nil
	return id
}

func newTool(b *memBucket, c linkCache) (*linkTool, *bytes.Buffer) {
	var out bytes.Buffer
	return &linkTool{obj: b, redis: c, out: &out}, &out
}

// infoOf runs link info on id and returns its JSON decoded and as printed.
func infoOf(t *testing.T, b *memBucket, id string) (map[string]any, string) {
	t.Helper()
	l, out := newTool(b, nil)
	if err := l.info(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got, out.String()
}

func TestLinkInfo(t *testing.T) {
	b := &memBucket{objs: map[string][]byte{}}
	id, _ := putLink(t, b, cmdSrc, `"v1"`)
	got, printed := infoOf(t, b, id)
	fph := links.HostFP(cmdFP, "example.org")
	for k, want := range map[string]any{"fp": cmdFP, "fph": fph, "site": "example.org", "host": "files.example.org",
		"strong": true, "secure": true, "verify": "ok", "id": id, "plat": nil, "fmt": nil} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
	if got["fp"] == got["fph"] {
		t.Error("fp equals fph")
	}
	for _, bad := range []string{"secret-path", "secret-query", `"src"`} {
		if strings.Contains(printed, bad) {
			t.Errorf("output carries %q", bad)
		}
	}
	l, _ := newTool(b, nil)
	if err := l.info(context.Background(), links.Prefix+strings.Repeat("0", 40-len(links.Prefix))); err == nil {
		t.Error("unknown id: no error")
	}
	b.ops = nil
	if err := l.info(context.Background(), strings.Repeat("a", 40)); err == nil || len(b.ops) != 0 {
		t.Errorf("torrent hash: err=%v ops=%v", err, b.ops)
	}
}

// info of a clip names its platform and format; its host and site are its
// page's, and neither the page nor the key nor the description is printed.
func TestLinkInfoClip(t *testing.T) {
	b := &memBucket{objs: map[string][]byte{}}
	id := putClip(t, b, "https://video.example.org/p/secret-key", "secret-key")
	got, printed := infoOf(t, b, id)
	for k, want := range map[string]any{"kind": "clip", "plat": "example", "fmt": "http-720p", "host": "video.example.org",
		"site": "example.org", "secure": true, "verify": "ok", "fph": links.HostFP(cmdFP, "example.org")} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
	for _, bad := range []string{"secret-key", `"page":`, `"key":`, `"desc":`} {
		if strings.Contains(printed, bad) {
			t.Errorf("output carries %q", bad)
		}
	}
}

func TestLinkKeys(t *testing.T) {
	b := &memBucket{objs: map[string][]byte{}}
	id1, d := putLink(t, b, "https://files.example.org/a/b.mp4", `"v1"`)
	id2, _ := putLink(t, b, "https://files.example.org/a/b.mp4", `"v2"`)
	l, out := newTool(b, nil)
	ctx := context.Background()
	if err := l.keys(ctx, "HTTPS://FILES.example.org/a/b.mp4#x", ""); err != nil {
		t.Fatal(err)
	}
	byURL := out.String()
	out.Reset()
	if err := l.keys(ctx, "", d.SK); err != nil {
		t.Fatal(err)
	}
	if out.String() != byURL {
		t.Errorf("by sk %q, by url %q", out.String(), byURL)
	}
	var got struct {
		SK  string
		IDs []string `json:"ids"`
	}
	json.Unmarshal(out.Bytes(), &got)
	want := []string{id1, id2}
	slices.Sort(want)
	if got.SK != d.SK || !slices.Equal(got.IDs, want) {
		t.Errorf("got %+v, want ids %v", got, want)
	}

	b.ops = nil
	err := l.keys(ctx, "https://files.example.org/b.mp4?token=t", "")
	if err == nil || len(b.ops) != 0 || strings.Contains(err.Error(), "files.example.org") {
		t.Errorf("signed: err=%v ops=%v", err, b.ops)
	}
	for _, c := range [][2]string{{"", ""}, {"https://files.example.org/a", d.SK}, {"", "abc"}, {"", strings.ToUpper(d.SK)}} {
		if l.keys(ctx, c[0], c[1]) == nil {
			t.Errorf("keys(%q, %q): no error", c[0], c[1])
		}
	}
}

func TestLinkRm(t *testing.T) {
	b := &memBucket{objs: map[string][]byte{}}
	id, d := putLink(t, b, cmdSrc, `"v1"`)
	c := &memCache{}
	l, out := newTool(b, c)
	if err := l.rm(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.objs[s.LinkKey(id)]; ok {
		t.Error("record still in S3")
	}
	if _, ok := b.objs["link-src/"+d.SK+"/"+id]; !ok {
		t.Error("marker deleted")
	}
	if !slices.Equal(c.deleted, []string{s.LinkKey(id)}) || !strings.Contains(out.String(), `"redis":"deleted"`) ||
		!strings.Contains(out.String(), `"s3":"deleted"`) {
		t.Errorf("cache %v, out %s", c.deleted, out.String())
	}
	// T6: an id with no record (deleted above, or mistyped) is said to be
	// absent, not deleted; a Redis copy left behind still goes.
	b.ops = nil
	l2, out2 := newTool(b, nil)
	if err := l2.rm(context.Background(), id); err != nil || !strings.Contains(out2.String(), `"redis":"off"`) ||
		!strings.Contains(out2.String(), `"s3":"absent"`) || slices.Contains(b.ops, "del "+s.LinkKey(id)) {
		t.Errorf("absent, no redis: err=%v out=%s ops=%v", err, out2.String(), b.ops)
	}
	l3, out3 := newTool(b, c)
	if err := l3.rm(context.Background(), id); err != nil || !strings.Contains(out3.String(), `"s3":"absent"`) ||
		len(c.deleted) != 2 {
		t.Errorf("absent, redis: err=%v out=%s cache %v", err, out3.String(), c.deleted)
	}
	b.ops = nil
	if err := l.rm(context.Background(), strings.Repeat("a", 40)); err == nil || len(b.ops) != 0 {
		t.Errorf("torrent hash: err=%v ops=%v", err, b.ops)
	}
}

// A nil *p.Redis in shared (USE_REDIS off) must leave the interface nil.
func TestLinkToolRedisWiring(t *testing.T) {
	b := &memBucket{objs: map[string][]byte{}}
	var nilRedis *p.Redis
	if l := linkToolOf(b, []s.StoreProvider{nilRedis}, nil); l.redis != nil {
		t.Error("nil *p.Redis leaked into the interface")
	}
	if l := linkToolOf(b, []s.StoreProvider{&p.Redis{}}, nil); l.redis == nil {
		t.Error("Redis in shared not wired")
	}
	if _, err := newLinkTool(nil, nil); err == nil || !strings.Contains(err.Error(), "USE_S3") {
		t.Errorf("no S3: %v", err)
	}
}
