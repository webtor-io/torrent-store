package services

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/webtor-io/torrent-store/links"
	pb "github.com/webtor-io/torrent-store/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

const (
	fpF   = "abababababababababababababababababababababababababababababababab" // 64 hex
	fpG   = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
	etag1 = "\"5f3a\""
	etag2 = "\"5f3b\""
	mtime = "Tue, 03 Nov 2026 10:00:00 GMT"
	srcA  = "https://files.example.org/a/b.mp4"
)

// direct is a valid descriptor of src (normalized here) with that ETag and fp,
// name "b.mp4", type video/mp4, 734003200 bytes.
func direct(t *testing.T, src, etag, fp string) (id string, raw []byte, d *links.Descriptor) {
	t.Helper()
	norm, err := links.Normalize(src)
	if err != nil {
		t.Fatal(err)
	}
	d = &links.Descriptor{V: 1, K: links.KindDirect, SK: links.SourceKey(norm), Src: norm,
		Size: 734003200, Type: "video/mp4", Name: "b.mp4", ETag: etag, FP: fp}
	if err = links.Verify(d.ID(), d); err != nil {
		t.Fatal(err)
	}
	return d.ID(), encode(t, d), d
}

// clipOf is a valid clip of plat "example": key at page, item 0, fmt
// "http-720p", name "Launch.mp4", video/mp4, 12582912 bytes, etag and fp given.
func clipOf(t *testing.T, page, key, etag, fp string) (id string, raw []byte, d *links.Descriptor) {
	t.Helper()
	d = &links.Descriptor{V: 1, K: links.KindClip, SK: links.ClipKey("example", key, 0), Plat: "example", Key: key,
		Page: page, Fmt: "http-720p", Size: 12582912, Type: "video/mp4", Name: "Launch.mp4", ETag: etag, FP: fp}
	if err := links.Verify(d.ID(), d); err != nil {
		t.Fatal(err)
	}
	return d.ID(), encode(t, d), d
}

func encode(t *testing.T, d *links.Descriptor) []byte {
	t.Helper()
	b, err := links.Encode(d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// linkServer is a Server with links over one in-memory tier and raw S3 obj,
// behind the scripted oracle a (set before SetLinks: the start line reads it).
func linkServer(t *testing.T) (srv *Server, tier *fakeProvider, obj *memObjects, a *fakeAbuse) {
	t.Helper()
	tier, obj = newFakeProvider("mem", true), newMemObjects()
	a = &fakeAbuse{byHash: map[string]bool{}, byDigest: map[string]bool{}}
	srv = NewServer(NewStore(nil), nil, nil, nil)
	srv.a = a
	srv.SetLinks(NewStoreOf("link", []StoreProvider{tier}), obj)
	return srv, tier, obj, a
}

func pushLink(srv *Server, raw []byte) (*pb.PushLinkReply, error) {
	return srv.PushLink(ctx, &pb.PushLinkRequest{Descriptor_: raw, Source: "site"})
}

func pullLink(srv *Server, id string) (*pb.PullLinkReply, error) {
	return srv.PullLink(ctx, &pb.PullLinkRequest{Id: id})
}

func mustPushLink(t *testing.T, srv *Server, raw []byte) {
	t.Helper()
	if _, err := pushLink(srv, raw); err != nil {
		t.Fatalf("PushLink: %v", err)
	}
}

func TestPushLink(t *testing.T) {
	srv, tier, obj, _ := linkServer(t)
	id, raw, d := direct(t, srcA, etag1, fpF)

	r, err := pushLink(srv, raw)
	if err != nil || r.GetId() != id || r.GetOutcome() != "created" {
		t.Fatalf("first: %v, %v; want %s created", r, err, id)
	}
	if !bytes.Equal(tier.torrents["link/"+id], raw) {
		t.Fatalf("tier holds %q", tier.torrents["link/"+id])
	}
	marker := "link-src/" + d.SK + "/" + id
	if _, err = obj.GetObject(ctx, marker); err != nil {
		t.Fatalf("marker: %v", err)
	}

	// A repeat marks the version again: a lost marker comes back.
	_ = obj.DeleteObject(ctx, marker)
	if r, err = pushLink(srv, raw); err != nil || r.GetOutcome() != "existing" {
		t.Fatalf("repeat: %v, %v; want existing", r, err)
	}
	if _, err = obj.GetObject(ctx, marker); err != nil {
		t.Fatalf("marker after the repeat: %v", err)
	}

	renamed := *d
	renamed.Name = "c.mp4"
	_, err = pushLink(srv, encode(t, &renamed))
	wantRefusal(t, err, codes.AlreadyExists, "")
	if !bytes.Equal(tier.torrents["link/"+id], raw) {
		t.Fatal("the first record was overwritten")
	}

	keys := len(tier.torrents)
	_, err = pushLink(srv, bytes.Replace(raw, []byte(":"), []byte(": "), 1))
	wantRefusal(t, err, codes.InvalidArgument, "")
	if len(tier.torrents) != keys {
		t.Fatal("a non-canonical descriptor was stored")
	}

	zip := *d
	zip.Type, zip.Name = "application/zip", "b.zip"
	_, err = pushLink(srv, encode(t, &zip))
	wantRefusal(t, err, codes.InvalidArgument, "")

	down := &failingPullProvider{newFakeProvider("mem", true)}
	srv.SetLinks(NewStoreOf("link", []StoreProvider{down}), obj)
	_, err = pushLink(srv, raw)
	wantRefusal(t, err, codes.Unavailable, "")
	if len(down.torrents) != 0 {
		t.Fatal("written over a tier that could not be read")
	}
}

func TestPullLink(t *testing.T) {
	srv, tier, _, _ := linkServer(t)
	id, raw, d := direct(t, srcA, etag1, fpF)
	mustPushLink(t, srv, raw)

	r, err := pullLink(srv, id)
	if err != nil || !bytes.Equal(r.GetDescriptor_(), raw) {
		t.Fatalf("PullLink: %v, %v", r, err)
	}
	_, err = pullLink(srv, links.Prefix+strings.Repeat("0", 28))
	wantRefusal(t, err, codes.NotFound, "")
	_, err = pullLink(srv, strings.Repeat("ab", 20))
	wantRefusal(t, err, codes.InvalidArgument, "")

	// Verify on read: another address under the same sk and ID. A fresh
	// server, so the record above is not answered from its pull cache.
	srv, tier, _, _ = linkServer(t)
	other := *d
	other.Src = "https://files.example.net/a/b.mp4"
	tier.torrents[LinkKey(id)] = encode(t, &other)
	// M2: a stored record that fails Verify is our fault, not the caller's:
	// Internal, which the TorrentStoreErrors alert counts. Files reads the same.
	_, err = pullLink(srv, id)
	wantRefusal(t, err, codes.Internal, "")
	_, err = srv.Files(ctx, &pb.FilesRequest{InfoHash: id})
	wantRefusal(t, err, codes.Internal, "")
	tier.torrents[LinkKey(id)] = []byte("{")
	_, err = pullLink(srv, id)
	wantRefusal(t, err, codes.Internal, "")
}

// TestStoplistTexts: a direct link (no description) gives the stoplist its
// name alone, so its check stays on the one-string path.
func TestStoplistTexts(t *testing.T) {
	for _, m := range []struct {
		desc string
		want []string
	}{
		{"", []string{"a.mp4"}},
		{"a post", []string{"a.mp4", "a post"}},
	} {
		if got := stoplistTexts(&links.Descriptor{Name: "a.mp4", Desc: m.desc}); !slices.Equal(got, m.want) {
			t.Errorf("desc %q: %q, want %q", m.desc, got, m.want)
		}
	}
}

func TestLinkGates(t *testing.T) {
	refused := func(t *testing.T, id string, err error) {
		t.Helper()
		wantRefusal(t, err, codes.PermissionDenied, "")
		if !strings.Contains(err.Error(), id) || strings.Contains(err.Error(), "files.example.org") {
			t.Fatalf("refusal text %q", err)
		}
	}
	id, raw, d := direct(t, srcA, etag1, fpF)

	t.Run("banned id", func(t *testing.T) {
		srv, _, _, a := linkServer(t)
		a.byHash[id] = true
		_, err := pushLink(srv, raw)
		refused(t, id, err)
		// Asked before the read: banned, not NotFound, with no record.
		_, err = pullLink(srv, id)
		refused(t, id, err)
		a.byHash[id] = false
		mustPushLink(t, srv, raw)
		a.byHash[id] = true
		_, err = pullLink(srv, id)
		refused(t, id, err)
	})
	t.Run("banned fp", func(t *testing.T) {
		srv, _, _, a := linkServer(t)
		a.byDigest[fpF] = true
		_, err := pushLink(srv, raw)
		refused(t, id, err)
	})
	t.Run("sk closes a version stored before the ban", func(t *testing.T) {
		srv, _, _, a := linkServer(t)
		mustPushLink(t, srv, raw)
		a.byHash[d.SK] = true
		_, err := pullLink(srv, id)
		refused(t, id, err)
	})
	t.Run("banned id closes the next version", func(t *testing.T) {
		srv, _, _, a := linkServer(t)
		mustPushLink(t, srv, raw)
		a.byHash[id] = true
		id2, raw2, _ := direct(t, srcA, etag2, fpG)
		_, err := pushLink(srv, raw2)
		refused(t, id2, err)
	})
	named := *d
	named.Name = "foo bar.mp4"
	stopped := encode(t, &named)
	t.Run("stoplist at push", func(t *testing.T) {
		srv, _, _, _ := linkServer(t)
		srv.sl = mustStoplist(t, noExceptFixture)
		_, err := pushLink(srv, stopped)
		refused(t, id, err)
	})
	t.Run("stoplist after the record", func(t *testing.T) {
		srv, _, _, _ := linkServer(t)
		mustPushLink(t, srv, stopped)
		srv.sl = mustStoplist(t, noExceptFixture)
		_, err := pullLink(srv, id)
		refused(t, id, err)
	})
	t.Run("stoplist on a clip's desc", func(t *testing.T) {
		cid, _, c := clipOf(t, "https://video.example.org/p/abc123", "abc123", etag1, fpF)
		for _, m := range []struct {
			desc, name string
			stop       bool
		}{
			{"foo bar", "Launch.mp4", true},
			{"a post", "foo bar.mp4", true},
			{"a post", "Launch.mp4", false},
		} {
			srv, _, _, _ := linkServer(t)
			srv.sl = mustStoplist(t, noExceptFixture)
			v := *c
			v.Desc, v.Name = m.desc, m.name
			_, err := pushLink(srv, encode(t, &v))
			if m.stop {
				refused(t, cid, err)
			} else if err != nil {
				t.Fatalf("desc %q, name %q: %v", m.desc, m.name, err)
			}
		}
	})
	t.Run("abuse down", func(t *testing.T) {
		srv, _, _, a := linkServer(t)
		mustPushLink(t, srv, raw)
		a.err = errors.New("down")
		r, err := pullLink(srv, id)
		if c := status.Code(err); c == codes.OK || c == codes.PermissionDenied || r != nil {
			t.Fatalf("PullLink with abuse-store down: %v, %v", r, err)
		}
	})
	t.Run("bans off", func(t *testing.T) {
		srv, _, obj, a := linkServer(t)
		srv.a = nil
		mustPushLink(t, srv, raw)
		if _, err := pullLink(srv, id); err != nil {
			t.Fatal(err)
		}
		if len(a.links) != 0 || obj.count("list", "link-src/") != 0 {
			t.Fatalf("bans off, yet %d questions and %d version lists", len(a.links), obj.count("list", "link-src/"))
		}
	})
}

// pastVersions marks n past versions of d's address that sort after id, plus
// id itself (a record lost after its marker was written) and a key that is
// not a link id, and returns the past ids in key order.
func pastVersions(t *testing.T, obj *memObjects, id string, d *links.Descriptor, n int) []string {
	t.Helper()
	if id >= links.Prefix+"ff" {
		t.Fatal("fixture: id must sort before the markers")
	}
	var ids []string
	for i := range n {
		pid := links.Prefix + fmt.Sprintf("ff%026x", i)
		ids = append(ids, pid)
		_ = obj.PutObject(ctx, "link-src/"+d.SK+"/"+pid, nil)
	}
	_ = obj.PutObject(ctx, "link-src/"+d.SK+"/"+id, nil)
	_ = obj.PutObject(ctx, "link-src/"+d.SK+"/x", nil)
	return ids
}

// pastAsked counts the questions about past versions in ids; the own id is
// never one.
func pastAsked(t *testing.T, a *fakeAbuse, id string, ids []string) int {
	t.Helper()
	n := 0
	for _, q := range a.links {
		if len(q.fp) == 0 && q.h == id {
			t.Fatal("own id asked as a past version")
		}
		if len(q.fp) == 0 && slices.Contains(ids, q.h) {
			n++
		}
	}
	return n
}

// S3: every past version is asked about, up to maxLinkVersions; a ban of the
// last one in key order closes the insert.
func TestPushLinkPastVersions(t *testing.T) {
	t.Run("all 200 asked", func(t *testing.T) {
		srv, _, obj, a := linkServer(t)
		id, raw, d := direct(t, srcA, etag1, fpF)
		ids := pastVersions(t, obj, id, d, maxLinkVersions)
		mustPushLink(t, srv, raw)
		if n := pastAsked(t, a, id, ids); n != maxLinkVersions {
			t.Fatalf("%d past versions asked, want %d", n, maxLinkVersions)
		}
	})
	t.Run("25th banned", func(t *testing.T) {
		srv, _, obj, a := linkServer(t)
		id, raw, d := direct(t, srcA, etag1, fpF)
		ids := pastVersions(t, obj, id, d, 25)
		a.byHash[ids[24]] = true
		_, err := pushLink(srv, raw)
		wantRefusal(t, err, codes.PermissionDenied, "")
	})
	// More past versions than are asked about: refused as a ban, with no
	// question about any of them and no address in the log.
	t.Run("201 refused", func(t *testing.T) {
		srv, tier, obj, a := linkServer(t)
		id, raw, d := direct(t, srcA, etag1, fpF)
		ids := pastVersions(t, obj, id, d, maxLinkVersions+1)
		hook := logtest.NewGlobal()
		defer hook.Reset()
		_, err := pushLink(srv, raw)
		wantRefusal(t, err, codes.PermissionDenied, "")
		if !strings.Contains(err.Error(), "restricted by the rightholder") {
			t.Fatalf("refusal %q, want the text of a ban", err)
		}
		if n := pastAsked(t, a, id, ids); n != 0 {
			t.Fatalf("%d past versions asked, want 0", n)
		}
		if _, ok := tier.torrents[LinkKey(id)]; ok {
			t.Fatal("stored past the refusal")
		}
		warned := false
		for _, e := range hook.AllEntries() {
			if line, _ := e.String(); strings.Contains(line, "files.example.org") {
				t.Fatalf("log line carries the address: %s", line)
			}
			warned = warned || e.Level == logrus.WarnLevel && e.Data["versions"] == maxLinkVersions+1
		}
		if !warned {
			t.Fatal("no warning naming the number of versions")
		}
	})
}

func hexDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A ban of fph closes the content on every address of its site and on no
// other site: the fp arm stays clean throughout, only sk+fph answers.
func TestHostFPBansSameHostOnly(t *testing.T) {
	srv, _, _, a := linkServer(t)
	versions := map[string]string{
		"A": "https://files.example.org/v.mp4?a=1",
		"B": "https://files.example.org/v.mp4?a=2",
		"C": "https://cdn.files.example.org/v.mp4",
		"D": "https://files.example.net/v.mp4",
	}
	ids := map[string]string{}
	for _, n := range []string{"A", "B", "C", "D"} {
		id, raw, _ := direct(t, versions[n], etag1, fpF)
		ids[n] = id
		mustPushLink(t, srv, raw)
	}
	a.byDigest[links.HostFP(fpF, "example.org")] = true
	for _, n := range []string{"B", "C"} {
		t.Run(n+" same site", func(t *testing.T) {
			_, err := pullLink(srv, ids[n])
			wantRefusal(t, err, codes.PermissionDenied, "")
		})
	}
	t.Run("D other site", func(t *testing.T) {
		if _, err := pullLink(srv, ids["D"]); err != nil {
			t.Fatalf("PullLink: %v; want OK", err)
		}
	})
	t.Run("E insert", func(t *testing.T) {
		_, raw, _ := direct(t, "https://files.example.org/v.mp4?a=3", etag1, fpF)
		_, err := pushLink(srv, raw)
		wantRefusal(t, err, codes.PermissionDenied, "")
	})
}

// RF 4: both digests reach abuse-store as 32 raw bytes, never 64 hex
// characters, which abuse-store would not compare.
func TestLinkChecksSendRawDigests(t *testing.T) {
	srv, _, _, a := linkServer(t)
	id, raw, d := direct(t, srcA, etag1, fpF)
	mustPushLink(t, srv, raw)
	a.links = nil
	if _, err := pullLink(srv, id); err != nil {
		t.Fatal(err)
	}
	for _, w := range []linkQuery{
		{id, hexDecode(t, fpF)},
		{d.SK, hexDecode(t, links.HostFP(fpF, "example.org"))},
	} {
		if !slices.ContainsFunc(a.links, func(q linkQuery) bool { return q.h == w.h && bytes.Equal(q.fp, w.fp) }) {
			t.Errorf("no check {%s, %x} among %v", w.h, w.fp, a.links)
		}
	}
	for _, q := range a.links {
		if len(q.fp) != 0 && len(q.fp) != 32 {
			t.Errorf("check {%s, %x}: %d bytes, want 32", q.h, q.fp, len(q.fp))
		}
	}
}

// RF 5, over the real Abuse: the clean verdict of Check{sk, fph of A} is not
// served to version B of the same address, whose fph is banned.
func TestLinkVerdictKeyedByBothArms(t *testing.T) {
	srv, _, _, _ := linkServer(t)
	idA, rawA, _ := direct(t, srcA, etag1, fpF)
	idB, rawB, _ := direct(t, srcA, etag2, fpG)
	// Stored behind the scripted oracle, so the real one has cached nothing.
	mustPushLink(t, srv, rawA)
	mustPushLink(t, srv, rawB)
	f := &fakeAbuseStore{banned: map[string]bool{}}
	srv.a = abuseOver(f, linkVerdictExpire)

	if _, err := pullLink(srv, idA); err != nil {
		t.Fatalf("PullLink A: %v", err)
	}
	f.ban(links.HostFP(fpG, "example.org"))
	_, err := pullLink(srv, idB)
	wantRefusal(t, err, codes.PermissionDenied, "")
	if f.bad != 0 {
		t.Fatalf("%d digests abuse-store would ignore", f.bad)
	}
}

func TestLookupLinks(t *testing.T) {
	srv, _, obj, _ := linkServer(t)
	id1, raw1, d := direct(t, srcA, etag1, fpF)
	id2, raw2, _ := direct(t, srcA, etag2, fpG)
	mustPushLink(t, srv, raw1)
	mustPushLink(t, srv, raw2)
	_ = obj.PutObject(ctx, "link-src/"+d.SK+"/x", nil)

	r, err := srv.LookupLinks(ctx, &pb.LookupLinksRequest{SourceKey: d.SK})
	want := []string{id1, id2}
	slices.Sort(want)
	if err != nil || !slices.Equal(r.GetIds(), want) {
		t.Fatalf("LookupLinks: %v, %v; want %v", r.GetIds(), err, want)
	}
	_, err = srv.LookupLinks(ctx, &pb.LookupLinksRequest{SourceKey: "ZZ"})
	wantRefusal(t, err, codes.InvalidArgument, "")

	noS3, _, _, _ := linkServer(t)
	noS3.SetLinks(noS3.ls, nil)
	mustPushLink(t, noS3, raw1) // no marker to write
	_, err = noS3.LookupLinks(ctx, &pb.LookupLinksRequest{SourceKey: d.SK})
	wantRefusal(t, err, codes.Unavailable, "")

	obj.failOn("list", "link-src/", errors.New("down"))
	_, err = srv.LookupLinks(ctx, &pb.LookupLinksRequest{SourceKey: d.SK})
	wantRefusal(t, err, codes.Unavailable, "")
}

var linkGateOutcomes = []string{linkAllowed, linkBanned, linkStoplist, linkHostDenied, linkInvalid, linkError}

func linkGateCounts() map[string]float64 {
	m := map[string]float64{}
	for _, o := range linkGateOutcomes {
		m[o] = testutil.ToFloat64(linkGateTotal.WithLabelValues(o))
	}
	return m
}

func TestLinkGateCounted(t *testing.T) {
	id, raw, d := direct(t, srcA, etag1, fpF)
	named := *d
	named.Name = "foo bar.mp4"
	stopped, sl := encode(t, &named), mustStoplist(t, noExceptFixture)
	for _, c := range []struct {
		name, want string // want "" is no series moved
		call       func(srv *Server, a *fakeAbuse) error
	}{
		{"insert", linkAllowed, func(srv *Server, _ *fakeAbuse) error { _, err := pushLink(srv, raw); return err }},
		{"banned id", linkBanned, func(srv *Server, a *fakeAbuse) error {
			a.byHash[id] = true
			_, err := pushLink(srv, raw)
			return err
		}},
		{"stoplist at push", linkStoplist, func(srv *Server, _ *fakeAbuse) error {
			srv.sl = sl
			_, err := pushLink(srv, stopped)
			return err
		}},
		{"not canonical", linkInvalid, func(srv *Server, _ *fakeAbuse) error {
			_, err := pushLink(srv, append([]byte(" "), raw...))
			return err
		}},
		{"abuse down", linkError, func(srv *Server, a *fakeAbuse) error {
			a.err = errors.New("down")
			_, err := pullLink(srv, id)
			return err
		}},
		{"unknown id", "", func(srv *Server, _ *fakeAbuse) error {
			_, err := pullLink(srv, links.Prefix+strings.Repeat("0", 28))
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, _, _, a := linkServer(t)
			if c.want == linkError {
				mustPushLink(t, srv, raw)
			}
			before := linkGateCounts()
			err := c.call(srv, a)
			if (err == nil) != (c.want == linkAllowed) {
				t.Fatalf("call: %v", err)
			}
			after := linkGateCounts()
			for _, o := range linkGateOutcomes {
				want := 0.0
				if o == c.want {
					want = 1
				}
				if d := after[o] - before[o]; d != want {
					t.Fatalf("%s moved by %v, want %v", o, d, want)
				}
			}
		})
	}
}

// Every link path once, with a logrus hook: the address, its path and its
// query reach no log line and no status text (§11 «Секрет в адресе»).
func TestLinkLogsCarryNoAddress(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	srv, _, _, a := linkServer(t)
	id, raw, d := direct(t, "https://files.example.org/secret-path/b.mp4?k=secret-query", etag1, fpF)
	renamed, named := *d, *d
	renamed.Name, named.Name = "c.mp4", "foo bar.mp4"

	var errs []error
	note := func(_ any, err error) { errs = append(errs, err) }
	note(pushLink(srv, raw))                 // created
	note(pushLink(srv, raw))                 // existing
	note(pushLink(srv, encode(t, &renamed))) // AlreadyExists
	note(pullLink(srv, id))                  // allowed
	srv.sl = mustStoplist(t, noExceptFixture)
	note(pushLink(srv, encode(t, &named))) // stoplist
	srv.sl = nil
	a.byHash[d.SK] = true
	note(pullLink(srv, id)) // banned
	a.err = errors.New("down")
	note(pullLink(srv, id)) // abuse down
	note(srv.LookupLinks(ctx, &pb.LookupLinksRequest{SourceKey: d.SK}))

	OK, AE, PD, UK := codes.OK, codes.AlreadyExists, codes.PermissionDenied, codes.Unknown
	noLeak(t, hook, errs, []codes.Code{OK, OK, AE, OK, PD, PD, UK, OK}, "files.example.org", "secret-path", "secret-query")
}

// The clip's page and key reach no log line and no status text either.
func TestClipLogsCarryNoPage(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	srv, _, _, a := linkServer(t)
	id, raw, d := clipOf(t, "https://video.example.org/p/secret-key", "secret-key", etag1, fpF)
	stopped := *d
	stopped.Desc = "foo bar"

	var errs []error
	note := func(_ any, err error) { errs = append(errs, err) }
	note(pushLink(srv, raw)) // created
	note(pushLink(srv, raw)) // existing
	note(srv.Files(ctx, &pb.FilesRequest{InfoHash: id}))
	note(pullLink(srv, id)) // allowed
	srv.sl = mustStoplist(t, noExceptFixture)
	note(pushLink(srv, encode(t, &stopped))) // stoplist on desc
	srv.sl = nil
	a.byHash[d.SK] = true
	note(pullLink(srv, id)) // banned

	OK, PD := codes.OK, codes.PermissionDenied
	noLeak(t, hook, errs, []codes.Code{OK, OK, OK, OK, PD, PD}, "secret-key", "video.example.org")
}

// noLeak fails t unless errs carry the codes want and no log line in hook, no
// field of one and no status text in errs contains any of leaks.
func noLeak(t *testing.T, hook *logtest.Hook, errs []error, want []codes.Code, leaks ...string) {
	t.Helper()
	if len(errs) != len(want) {
		t.Fatalf("%d calls, want %d", len(errs), len(want))
	}
	for i, err := range errs {
		if status.Code(err) != want[i] {
			t.Fatalf("call %d: %v, want %v", i, err, want[i])
		}
	}

	var texts []string
	for _, e := range hook.AllEntries() {
		texts = append(texts, e.Message)
		for _, v := range e.Data {
			texts = append(texts, fmt.Sprint(v))
		}
	}
	for _, err := range errs {
		if err != nil {
			texts = append(texts, err.Error())
		}
	}
	if len(hook.AllEntries()) == 0 {
		t.Fatal("no log line reached the hook")
	}
	for _, s := range texts {
		for _, f := range leaks {
			if strings.Contains(s, f) {
				t.Fatalf("%q leaks %q", s, f)
			}
		}
	}
}

// bufClient serves srv over bufconn with the server's own interceptors (as
// TestGRPCHandledTotal does): the caller sees the status as it crosses the wire.
func bufClient(t *testing.T, srv *Server) pb.TorrentStoreClient {
	t.Helper()
	gs := (&GRPCServer{s: srv}).newServer()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return pb.NewTorrentStoreClient(conn)
}

// The seeder 8715643 tells a refusal by "PermissionDenied" in the error text
// (TWS/server/services/web_seeder.go:276-280) and then never goes to Vault.
func TestTorrentRPCsRefuseLinkClass(t *testing.T) {
	srv, _, _, a := linkServer(t)
	id, raw, _ := direct(t, srcA, etag1, fpF)
	mustPushLink(t, srv, raw)
	// A gate before the branch would answer the ban, without the reason.
	a.byHash[id], a.links = true, nil
	cl := bufClient(t, srv)
	for name, call := range map[string]func() error{
		"Pull":            func() error { _, err := cl.Pull(ctx, &pb.PullRequest{InfoHash: id}); return err },
		"Pull upper case": func() error { _, err := cl.Pull(ctx, &pb.PullRequest{InfoHash: strings.ToUpper(id)}); return err },
		"Fingerprint":     func() error { _, err := cl.Fingerprint(ctx, &pb.FingerprintRequest{InfoHash: id}); return err },
		"Fingerprint upper": func() error {
			_, err := cl.Fingerprint(ctx, &pb.FingerprintRequest{InfoHash: strings.ToUpper(id)})
			return err
		},
	} {
		err := call()
		if status.Code(err) != codes.PermissionDenied || refusalReason(err) != reasonLinkClass || !strings.Contains(err.Error(), "PermissionDenied") {
			t.Fatalf("%s: %v, reason %q; want PermissionDenied, %s", name, err, refusalReason(err), reasonLinkClass)
		}
	}
	if len(a.links) != 0 {
		t.Fatalf("abuse-store asked %d times", len(a.links))
	}
}

func TestFilesOfLink(t *testing.T) {
	srv, _, _, a := linkServer(t)
	id, raw, d := direct(t, srcA, etag1, fpF)
	mustPushLink(t, srv, raw)
	want := &pb.FilesReply{
		Name:    "b.mp4",
		Files:   []*pb.FileInfo{{Path: []string{"b.mp4"}, Length: 734003200}},
		Private: proto.Bool(false),
		Link:    &pb.LinkInfo{Kind: "direct", Host: "files.example.org", Fp: fpF, Fph: links.HostFP(fpF, "example.org"), Secure: true, Strong: true},
	}
	for _, h := range []string{id, strings.ToUpper(id)} {
		r, err := srv.Files(ctx, &pb.FilesRequest{InfoHash: h})
		if err != nil || !proto.Equal(r, want) {
			t.Fatalf("Files(%s): %v, %v; want %v", h, r, err, want)
		}
		if r.GetLink().GetFph() == r.GetLink().GetFp() {
			t.Fatalf("Files(%s): fph is fp", h)
		}
	}

	plain := *d
	plain.Src = "http://files.example.org/a/b.mp4"
	plain.SK = links.SourceKey(plain.Src)
	plain.ETag, plain.MTime = `W/"x"`, mtime
	mustPushLink(t, srv, encode(t, &plain))
	r, err := srv.Files(ctx, &pb.FilesRequest{InfoHash: plain.ID()})
	if err != nil || r.GetLink().GetSecure() || r.GetLink().GetStrong() || r.GetLink().GetHost() != "files.example.org" {
		t.Fatalf("Files of an http link with a weak etag: %v, %v", r, err)
	}

	a.byHash[d.SK] = true
	_, err = srv.Files(ctx, &pb.FilesRequest{InfoHash: id})
	wantRefusal(t, err, codes.PermissionDenied, "")
}

// A clip is stored and gated as a direct link; its host, site and fph are its
// page's, its link info carries the post's description, and the post pasted
// from another site of the platform is the same ID.
func TestClipLink(t *testing.T) {
	srv, tier, obj, a := linkServer(t)
	id, _, d := clipOf(t, "https://video.example.org/p/abc123", "abc123", etag1, fpF)
	d.Desc = "a post\nline two"
	raw := encode(t, d)
	r, err := pushLink(srv, raw)
	if err != nil || r.GetId() != id || r.GetOutcome() != "created" {
		t.Fatalf("PushLink: %v, %v; want %s created", r, err, id)
	}
	if _, err = obj.GetObject(ctx, "link-src/"+d.SK+"/"+id); err != nil {
		t.Fatalf("marker: %v", err)
	}
	fph := links.HostFP(fpF, "example.org")
	want := &pb.FilesReply{
		Name:    "Launch.mp4",
		Files:   []*pb.FileInfo{{Path: []string{"Launch.mp4"}, Length: 12582912}},
		Private: proto.Bool(false),
		Link:    &pb.LinkInfo{Kind: "clip", Host: "video.example.org", Fp: fpF, Fph: fph, Secure: true, Strong: true, Desc: "a post\nline two"},
	}
	if f, err := srv.Files(ctx, &pb.FilesRequest{InfoHash: id}); err != nil || !proto.Equal(f, want) {
		t.Fatalf("Files: %v, %v; want %v", f, err, want)
	}
	if !slices.ContainsFunc(a.links, func(q linkQuery) bool { return q.h == d.SK && bytes.Equal(q.fp, hexDecode(t, fph)) }) {
		t.Fatalf("no check {sk, fph of the page's site} among %v", a.links)
	}

	other := *d
	other.Page = "https://example.net/p/abc123"
	if other.ID() != id {
		t.Fatalf("another site: ID %s, want %s", other.ID(), id)
	}
	_, err = pushLink(srv, encode(t, &other))
	wantRefusal(t, err, codes.AlreadyExists, "")
	if !bytes.Equal(tier.torrents[LinkKey(id)], raw) {
		t.Fatal("the first record was overwritten")
	}

	a.byDigest[fph] = true
	_, err = pullLink(srv, id)
	wantRefusal(t, err, codes.PermissionDenied, "")
}

func TestTouchOfLink(t *testing.T) {
	srv, _, _, a := linkServer(t)
	id, raw, _ := direct(t, srcA, etag1, fpF)
	mustPushLink(t, srv, raw)
	a.links = nil
	r, err := srv.Touch(ctx, &pb.TouchRequest{InfoHash: id, Caller: &pb.Caller{Internal: true}})
	if err != nil || r.GetAccess() != "allowed" || len(a.links) != 0 {
		t.Fatalf("Touch: %v, %v, %d questions to abuse-store", r, err, len(a.links))
	}
	_, err = srv.Touch(ctx, &pb.TouchRequest{InfoHash: links.Prefix + strings.Repeat("0", 28)})
	wantRefusal(t, err, codes.NotFound, "")
}

// Editing the ConfigMap refuses a stored link without a restart.
func TestLinkDenyHosts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "LINK_DENY_HOSTS")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	clock := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	write("example.org")
	srv, _, _, _ := linkServer(t)
	srv.SetDenyHosts(links.NewDenyFile(path, func() time.Time { return clock }))
	denied := func() float64 { return testutil.ToFloat64(linkGateTotal.WithLabelValues(linkHostDenied)) }
	before := denied()

	nid, nraw, _ := direct(t, "https://files.example.net/a/b.mp4", etag1, fpF)
	mustPushLink(t, srv, nraw)
	_, raw, _ := direct(t, "https://cdn.example.org/a/b.mp4", etag1, fpF)
	_, err := pushLink(srv, raw)
	wantRefusal(t, err, codes.PermissionDenied, reasonHostDenied)
	// A clip's host is its page's.
	_, craw, _ := clipOf(t, "https://video.example.org/p/abc123", "abc123", etag1, fpF)
	_, err = pushLink(srv, craw)
	wantRefusal(t, err, codes.PermissionDenied, reasonHostDenied)
	if _, err = pullLink(srv, nid); err != nil {
		t.Fatalf("PullLink of another host: %v", err)
	}
	if _, err = srv.Files(ctx, &pb.FilesRequest{InfoHash: nid}); err != nil {
		t.Fatalf("Files of another host: %v", err)
	}

	write("*")
	clock = clock.Add(links.DenyReload)
	_, err = pullLink(srv, nid)
	wantRefusal(t, err, codes.PermissionDenied, reasonHostDenied)
	_, err = srv.Files(ctx, &pb.FilesRequest{InfoHash: nid})
	wantRefusal(t, err, codes.PermissionDenied, reasonHostDenied)
	if d := denied() - before; d != 4 {
		t.Fatalf("host_denied moved by %v, want 4", d)
	}
}

func TestSetDenyHostsLine(t *testing.T) {
	line := func(d *links.DenyFile) string {
		hook := logtest.NewGlobal()
		defer hook.Reset()
		NewServer(NewStore(nil), nil, nil, nil).SetDenyHosts(d)
		if len(hook.AllEntries()) != 1 {
			t.Fatalf("%d lines", len(hook.AllEntries()))
		}
		return hook.LastEntry().Message
	}
	if l := line(nil); l != "link deny hosts: off, LINK_DENY_HOSTS_FILE is not set" {
		t.Fatalf("off: %q", l)
	}
	if l := line(links.NewDenyFile("/etc/webtor/links/LINK_DENY_HOSTS", nil)); l != "link deny hosts: /etc/webtor/links/LINK_DENY_HOSTS, re-read every 30s" {
		t.Fatalf("on: %q", l)
	}
}

// expiring is a tier whose records live ttl, as Badger and Redis.
type expiring struct {
	*fakeProvider
	ttl time.Duration
}

func (e expiring) Expire() time.Duration { return e.ttl }

func TestSetLinksStartLines(t *testing.T) {
	lines := func(srv *Server, obj RecordObjects, tiers []StoreProvider) []string {
		hook := logtest.NewGlobal()
		defer hook.Reset()
		srv.SetLinks(NewStoreOf("link", tiers), obj)
		var out []string
		for _, e := range hook.AllEntries() {
			out = append(out, e.Message)
		}
		return out
	}
	// M5: the line names the last tier and its TTL, whatever they are.
	for _, c := range []struct {
		tiers []StoreProvider
		want  string
	}{
		{[]StoreProvider{expiring{newFakeProvider("badger", true), time.Hour}},
			"links: descriptors live in badger for 1h0m0s, S3 is not configured"},
		{[]StoreProvider{expiring{newFakeProvider("badger", true), time.Hour}, expiring{newFakeProvider("redis", true), 24 * time.Hour}},
			"links: descriptors live in redis for 24h0m0s, S3 is not configured"},
	} {
		off := lines(NewServer(NewStore(nil), nil, nil, nil), nil, c.tiers)
		for _, l := range []string{"link bans: off, abuse-store is not configured", c.want} {
			if !slices.Contains(off, l) {
				t.Fatalf("lines %q lack %q", off, l)
			}
		}
	}
	srv := NewServer(NewStore(nil), nil, nil, nil)
	srv.a = &fakeAbuse{}
	on := lines(srv, newMemObjects(), []StoreProvider{expiring{newFakeProvider("badger", true), time.Hour}})
	if !slices.Contains(on, "link bans: on") {
		t.Fatalf("lines %q lack link bans: on", on)
	}
	for _, l := range on {
		if strings.Contains(l, "descriptors live") {
			t.Fatalf("S3 configured, yet %q", l)
		}
	}
}
