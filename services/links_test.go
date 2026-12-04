package services

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/webtor-io/torrent-store/links"
	pb "github.com/webtor-io/torrent-store/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	_, err = pullLink(srv, id)
	wantRefusal(t, err, codes.InvalidArgument, "")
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

func TestPushLinkPastVersionsCapped(t *testing.T) {
	srv, _, obj, a := linkServer(t)
	id, raw, d := direct(t, srcA, etag1, fpF)
	// Markers sort after id, and id has one too (a record lost after its
	// marker was written): the first 20 past versions are the first 20 others.
	if id >= links.Prefix+"ff" {
		t.Fatal("fixture: id must sort before the markers")
	}
	markers := map[string]bool{}
	for i := range 25 {
		pid := links.Prefix + fmt.Sprintf("ff%026x", i)
		markers[pid] = true
		_ = obj.PutObject(ctx, "link-src/"+d.SK+"/"+pid, nil)
	}
	_ = obj.PutObject(ctx, "link-src/"+d.SK+"/"+id, nil)
	_ = obj.PutObject(ctx, "link-src/"+d.SK+"/x", nil)

	mustPushLink(t, srv, raw)
	past := 0
	for _, q := range a.links {
		if len(q.fp) == 0 && q.h == id {
			t.Fatal("own id asked as a past version")
		}
		if len(q.fp) == 0 && markers[q.h] {
			past++
		}
	}
	if past != maxLinkVersions {
		t.Fatalf("%d past versions asked, want %d", past, maxLinkVersions)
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
	want := []codes.Code{OK, OK, AE, OK, PD, PD, UK, OK}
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
		for _, f := range []string{"files.example.org", "secret-path", "secret-query"} {
			if strings.Contains(s, f) {
				t.Fatalf("%q leaks %q", s, f)
			}
		}
	}
}

func TestSetLinksStartLines(t *testing.T) {
	lines := func(srv *Server, obj RecordObjects) []string {
		hook := logtest.NewGlobal()
		defer hook.Reset()
		srv.SetLinks(NewStoreOf("link", nil), obj)
		var out []string
		for _, e := range hook.AllEntries() {
			out = append(out, e.Message)
		}
		return out
	}
	off := lines(NewServer(NewStore(nil), nil, nil, nil), nil)
	for _, l := range []string{
		"link bans: off, abuse-store is not configured",
		"links: descriptors live in Badger for an hour, S3 is not configured",
	} {
		if !slices.Contains(off, l) {
			t.Fatalf("lines %q lack %q", off, l)
		}
	}
	srv := NewServer(NewStore(nil), nil, nil, nil)
	srv.a = &fakeAbuse{}
	on := lines(srv, newMemObjects())
	if !slices.Contains(on, "link bans: on") {
		t.Fatalf("lines %q lack link bans: on", on)
	}
	for _, l := range on {
		if strings.Contains(l, "Badger") {
			t.Fatalf("S3 configured, yet %q", l)
		}
	}
}
