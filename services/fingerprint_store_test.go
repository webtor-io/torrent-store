package services

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	log "github.com/sirupsen/logrus"
	pb "github.com/webtor-io/torrent-store/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestBuildAndParseFingerprintRoundTrip(t *testing.T) {
	torrent := makeMultiFileTorrent(t, "x", []metainfo.FileInfo{
		{Path: []string{"a"}, Length: 1},
	})
	blob, err := buildFingerprint(torrent)
	if err != nil {
		t.Fatalf("buildFingerprint: %v", err)
	}
	got := parseFingerprint(blob)
	if len(got) == 0 {
		t.Fatal("round trip produced no fingerprints")
	}
	for _, f := range got {
		if len(f.Value) != 64 {
			t.Fatalf("round trip lost the digest: %+v", f)
		}
	}
	if strings.Contains(string(blob), ":") {
		t.Fatalf("blob should be bare hex now: %q", blob)
	}
}

// A future writer may add a fingerprint kind or a trailing column. Older
// readers must skip what they cannot parse instead of failing the whole read.
func TestParseFingerprintToleratesJunk(t *testing.T) {
	blob := []byte(strings.Join([]string{
		"abc\t123",
		"",
		"v1layout:legacy\t456", // blob written before the scheme label was dropped
		":\t1",                 // no digest at all
		"def\t789\textra-column-from-a-newer-writer",
		"nolength",
	}, "\n"))
	got := parseFingerprint(blob)
	if len(got) != 4 {
		t.Fatalf("parsed %d fingerprints, want 4: %+v", len(got), got)
	}
	if got[0].Value != "abc" || got[0].Length != 123 {
		t.Fatalf("first entry wrong: %+v", got[0])
	}
	if got[1].Value != "legacy" {
		t.Fatalf("legacy scheme prefix should be stripped: %+v", got[1])
	}
	if got[2].Value != "def" {
		t.Fatalf("extra column should be tolerated: %+v", got[2])
	}
	if got[3].Length != 0 {
		t.Fatalf("missing length should default to 0: %+v", got[3])
	}
}

// Mirrors TestStoreManifestBuildOnceAndBackfill: derive once, persist to the
// tiers that opt in, skip the one that opts out.
func TestStoreFingerprintBuildOnceAndCache(t *testing.T) {
	fast := newFakeProvider("fast", true)
	slow := newFakeProvider("slow", true)
	optOut := newFakeProvider("optout", false)
	store := NewStore([]StoreProvider{fast, slow, optOut})

	torrent := makeMultiFileTorrent(t, "x", []metainfo.FileInfo{
		{Path: []string{"a"}, Length: 1},
	})
	const h = "deadbeef"
	_, _ = fast.Push(context.Background(), h, torrent)
	_, _ = slow.Push(context.Background(), h, torrent)

	var builds int
	build := func(b []byte) ([]byte, error) {
		builds++
		return buildFingerprint(b)
	}

	out, err := store.Fingerprint(context.Background(), h, build)
	if err != nil {
		t.Fatal(err)
	}
	if builds != 1 {
		t.Fatalf("builds = %d, want 1", builds)
	}
	// Persisting is off the request path now, so wait for it rather than
	// asserting immediately.
	waitFor(t, func() bool {
		fast.mu.Lock()
		slow.mu.Lock()
		defer fast.mu.Unlock()
		defer slow.mu.Unlock()
		return len(fast.fingerprints[h]) > 0 && len(slow.fingerprints[h]) > 0
	}, "fingerprint not cached in the opted-in tiers")
	optOut.mu.Lock()
	defer optOut.mu.Unlock()
	if len(optOut.fingerprints) != 0 {
		t.Fatal("opted-out tier must not cache fingerprints")
	}
	if len(parseFingerprint(out)) == 0 {
		t.Fatalf("cached blob does not parse back: %q", out)
	}
}

// A hit in a lower tier must backfill the faster ones, so the next read is
// served without walking down again.
func TestStoreFingerprintBackfillsUpperTier(t *testing.T) {
	fast := newFakeProvider("fast", true)
	slow := newFakeProvider("slow", true)
	store := NewStore([]StoreProvider{fast, slow})

	const h = "cafebabe"
	payload := []byte("abc\t123\n")
	_, _ = slow.PushDerived(context.Background(), DerivedFingerprint, h, payload)

	build := func([]byte) ([]byte, error) {
		t.Fatal("build must not run when a lower tier already has the value")
		return nil, nil
	}
	out, err := store.Fingerprint(context.Background(), h, build)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != string(payload) {
		t.Fatalf("got %q, want %q", out, payload)
	}
	if string(fast.fingerprints[h]) != string(payload) {
		t.Fatal("upper tier was not backfilled")
	}
}

// The RPC path: derive once, serve from cache after, and keep returning the
// same values. Mirrors the Files handler, so the same guarantees apply.
func TestServerFingerprintServesAndCaches(t *testing.T) {
	p := newFakeProvider("mem", true)
	raw := makeRawTorrent(t, validInfo())
	mi, err := metainfo.Load(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	h := mi.HashInfoBytes().HexString()
	p.torrents[h] = raw

	srv := NewServer(NewStore([]StoreProvider{p}), nil, nil, nil)
	first, err := srv.Fingerprint(context.Background(), &pb.FingerprintRequest{InfoHash: h})
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	if first.GetValue() == "" || first.GetLength() == 0 {
		t.Fatalf("malformed fingerprint in reply: %+v", first)
	}
	waitFor(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.fingerprints[h]) > 0
	}, "derived fingerprint was not cached")

	// A second call must not need the torrent at all: drop it and check the
	// reply still comes back identical, proving it is served from the cache.
	delete(p.torrents, h)
	second, err := srv.Fingerprint(context.Background(), &pb.FingerprintRequest{InfoHash: h})
	if err != nil {
		t.Fatalf("second fingerprint: %v", err)
	}
	if second.GetValue() != first.GetValue() || second.GetLength() != first.GetLength() {
		t.Fatalf("cached reply differs: %+v vs %+v", second, first)
	}
}

func TestServerFingerprintUnknownHash(t *testing.T) {
	srv := NewServer(NewStore([]StoreProvider{newFakeProvider("mem", true)}), nil, nil, nil)
	_, err := srv.Fingerprint(context.Background(), &pb.FingerprintRequest{InfoHash: "nosuchhash"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("code = %v (err %v), want NotFound", status.Code(err), err)
	}
}

// The abuse lookup takes a raw digest. Anything that cannot be one yields nil
// rather than a query that could only ever miss.
func TestFingerprintDigestRejectsUnusable(t *testing.T) {
	good := strings.Repeat("ab", 32) // 64 hex chars -> 32 bytes
	for name, blob := range map[string]string{
		"not hex":     "nothex!!" + strings.Repeat("0", 56) + "\t1",
		"wrong width": strings.Repeat("ab", 16) + "\t1",
		"empty":       "",
	} {
		if d := fingerprintDigest([]byte(blob)); d != nil {
			t.Fatalf("%s: expected nil, got %x", name, d)
		}
	}
	if d := fingerprintDigest([]byte(good + "\t1")); len(d) != 32 {
		t.Fatalf("a usable digest was rejected: %x", d)
	}
	// A blob written before the scheme label was dropped still yields one.
	if d := fingerprintDigest([]byte("v1layout:" + good + "\t1")); len(d) != 32 {
		t.Fatalf("legacy blob rejected: %x", d)
	}
}

// fakeAbuse is a scripted blocking oracle.
type fakeAbuse struct {
	mu        sync.Mutex // both checks are called from several goroutines
	byHash    map[string]bool
	byDigest  map[string]bool
	err       error
	fpQueries int
	links     []linkQuery
}

// linkQuery is one Link call as fakeAbuse saw it.
type linkQuery struct {
	h  string
	fp []byte
}

// Link answers like abuse-store's Check: banned when either arm is.
func (f *fakeAbuse) Link(_ context.Context, h string, fp []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.links = append(f.links, linkQuery{h, bytes.Clone(fp)})
	if f.err != nil {
		return false, f.err
	}
	return f.byHash[h] || f.byDigest[hex.EncodeToString(fp)], nil
}

func (f *fakeAbuse) Get(_ context.Context, h string) (bool, error) { return f.byHash[h], nil }

func (f *fakeAbuse) CheckFingerprint(_ context.Context, fp []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fpQueries++
	if f.err != nil {
		return false, f.err
	}
	return f.byDigest[hex.EncodeToString(fp)], nil
}

// serverWithTorrent stores a torrent and returns a server wired to the oracle.
func serverWithTorrent(t *testing.T, a abuseChecker) (*Server, string, []byte) {
	t.Helper()
	p := newFakeProvider("mem", true)
	raw := makeRawTorrent(t, validInfo())
	mi, err := metainfo.Load(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	h := mi.HashInfoBytes().HexString()
	p.torrents[h] = raw
	srv := NewServer(NewStore([]StoreProvider{p}), nil, nil, nil)
	srv.a = a
	return srv, h, raw
}

// digestOf returns the digest the server will look up for this torrent.
func digestOf(t *testing.T, raw []byte) string {
	t.Helper()
	blob, err := buildFingerprint(raw)
	if err != nil {
		t.Fatalf("buildFingerprint: %v", err)
	}
	d := fingerprintDigest(blob)
	if len(d) != 32 {
		t.Fatalf("expected a 32-byte digest, got %d bytes", len(d))
	}
	return hex.EncodeToString(d)
}

// The whole point: an infohash nobody ever reported is refused because its
// payload is blocked under some other one.
func TestPayloadBlockedUnderAnotherInfohash(t *testing.T) {
	a := &fakeAbuse{byHash: map[string]bool{}, byDigest: map[string]bool{}}
	srv, h, raw := serverWithTorrent(t, a)
	a.byDigest[digestOf(t, raw)] = true

	// The first call for this torrent, with no fingerprint cached. The
	// second one finds it cached.
	for range 2 {
		if _, err := srv.Files(context.Background(), &pb.FilesRequest{InfoHash: h}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Files: code = %v (err %v), want PermissionDenied", status.Code(err), err)
		}
		waitFor(t, func() bool {
			_, err := srv.s.pullDerived(context.Background(), DerivedFingerprint, h, 0)
			return err == nil
		}, "Files did not persist the fingerprint")
	}
	if _, err := srv.Pull(context.Background(), &pb.PullRequest{InfoHash: h}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Pull: code = %v (err %v), want PermissionDenied", status.Code(err), err)
	}
	// And refused at ingest, so it is never stored in the first place.
	if _, err := srv.Push(context.Background(), &pb.PushRequest{Torrent: raw}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Push: code = %v (err %v), want PermissionDenied", status.Code(err), err)
	}
}

// Negative control: with the same wiring but the payload not blocked, all
// three succeed. Without this the test above would pass on any failure.
func TestPayloadNotBlockedPassesThrough(t *testing.T) {
	a := &fakeAbuse{byHash: map[string]bool{}, byDigest: map[string]bool{}}
	srv, h, raw := serverWithTorrent(t, a)

	if _, err := srv.Files(context.Background(), &pb.FilesRequest{InfoHash: h}); err != nil {
		t.Fatalf("Files: %v", err)
	}
	if _, err := srv.Pull(context.Background(), &pb.PullRequest{InfoHash: h}); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if _, err := srv.Push(context.Background(), &pb.PushRequest{Torrent: raw}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if a.fpQueries == 0 {
		t.Fatal("payload was never actually looked up")
	}
}

// A flaky lookup must not take the service down: the infohash arm is the hard
// gate and has already run.
func TestPayloadLookupFailureIsNotFatal(t *testing.T) {
	a := &fakeAbuse{byHash: map[string]bool{}, byDigest: map[string]bool{}, err: errors.New("upstream down")}
	srv, h, _ := serverWithTorrent(t, a)
	if _, err := srv.Files(context.Background(), &pb.FilesRequest{InfoHash: h}); err != nil {
		t.Fatalf("a failing payload lookup blocked the request: %v", err)
	}
}

// slowStorage is storage whose slow reads wait to be released.
type slowStorage struct {
	*fakeProvider
	slow    func(what, h string) bool // what is a DerivedKind, or "torrent"
	deaf    bool                      // doesn't give up with its caller: Redis doesn't, S3 does
	asked   chan string
	release chan struct{}
}

func (p *slowStorage) wait(ctx context.Context, what, h string) error {
	if !p.slow(what, h) {
		return nil
	}
	p.asked <- h
	done := ctx.Done()
	if p.deaf {
		done = nil
	}
	select {
	case <-p.release:
		return nil
	case <-done:
		return ctx.Err()
	}
}

func (p *slowStorage) Pull(ctx context.Context, h string) ([]byte, error) {
	if err := p.wait(ctx, "torrent", h); err != nil {
		return nil, err
	}
	return p.fakeProvider.Pull(ctx, h)
}

func (p *slowStorage) PullDerived(ctx context.Context, kind DerivedKind, h string) ([]byte, error) {
	if err := p.wait(ctx, string(kind), h); err != nil {
		return nil, err
	}
	return p.fakeProvider.PullDerived(ctx, kind, h)
}

func (p *slowStorage) PushDerived(ctx context.Context, kind DerivedKind, h string, blob []byte) (bool, error) {
	if kind == DerivedFingerprint {
		time.Sleep(time.Millisecond) // long enough for a caller to leave
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	return p.fakeProvider.PushDerived(ctx, kind, h, blob)
}

func serverWithSlowStorage(t *testing.T, a abuseChecker, slow func(what, h string) bool) (*Server, *slowStorage, string, []byte) {
	t.Helper()
	fast, h, raw := serverWithTorrent(t, a)
	p := &slowStorage{
		fakeProvider: fast.s.providers[0].(meteredProvider).StoreProvider.(*fakeProvider),
		slow:         slow,
		asked:        make(chan string, 1000),
		release:      make(chan struct{}),
	}
	srv := NewServer(NewStore([]StoreProvider{p}), nil, nil, nil)
	srv.a = a
	return srv, p, h, raw
}

func files(ctx context.Context, srv *Server, h string) chan error {
	res := make(chan error, 1)
	go func() {
		_, err := srv.Files(ctx, &pb.FilesRequest{InfoHash: h})
		res <- err
	}()
	return res
}

// The lookup is shared. The caller it started for goes away, and the one that
// joined it is still refused.
func TestPayloadCheckOutlivesTheFirstCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &fakeAbuse{byHash: map[string]bool{}, byDigest: map[string]bool{}}
		srv, p, h, raw := serverWithSlowStorage(t, a, func(what, _ string) bool { return what == string(DerivedFingerprint) })
		a.byDigest[digestOf(t, raw)] = true

		ctx, cancel := context.WithCancel(context.Background())
		first := files(ctx, srv, h)
		<-p.asked
		second := files(context.Background(), srv, h)
		synctest.Wait() // the second one has joined
		cancel()
		synctest.Wait()
		close(p.release)
		<-first
		if err := <-second; status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Files: code = %v (err %v), want PermissionDenied", status.Code(err), err)
		}
		time.Sleep(time.Second)
		if _, err := p.fakeProvider.PullDerived(context.Background(), DerivedFingerprint, h); err != nil {
			t.Fatalf("the fingerprint is not saved: %v", err)
		}
	})
}

// So does a Pull that runs at the same time: its caller goes away, and the
// fingerprint is still there to check.
func TestFingerprintDoesNotJoinPull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, p, h, _ := serverWithSlowStorage(t, nil, func(what, _ string) bool { return what == "torrent" })
		ctx, cancel := context.WithCancel(context.Background())
		go func() { _, _ = srv.s.Pull(ctx, h) }()
		<-p.asked
		res := make(chan error, 1)
		go func() {
			_, err := srv.s.Fingerprint(context.Background(), h, buildFingerprint)
			res <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		close(p.release)
		if err := <-res; err != nil {
			t.Fatalf("Fingerprint: %v", err)
		}
		time.Sleep(time.Second) // it is saved in the background
	})
}

// Files answers without the check when storage is stuck, even if that doesn't
// give up with its caller. Other torrents don't wait for it: their manifests
// are served, and their payloads checked.
func TestPayloadCheckIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &fakeAbuse{byHash: map[string]bool{}, byDigest: map[string]bool{}}
		var h string
		srv, p, blocked, raw := serverWithSlowStorage(t, a, func(what, asked string) bool {
			return what == string(DerivedFingerprint) && asked != h
		})
		h = blocked
		a.byDigest[digestOf(t, raw)] = true
		p.deaf = true
		const stuck = "stuck"
		p.torrents[stuck] = raw

		start := time.Now()
		res := files(context.Background(), srv, stuck)
		var others sync.WaitGroup
		for i := range 40 { // more than a lazymap runs at once
			others.Go(func() { _, _ = srv.s.Fingerprint(context.Background(), strconv.Itoa(i), buildFingerprint) })
		}
		synctest.Wait()
		if err := <-files(context.Background(), srv, h); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Files of a blocked payload: code = %v (err %v), want PermissionDenied", status.Code(err), err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("a torrent waited %v for the fingerprints of others", d)
		}
		if err := <-res; err != nil {
			t.Fatalf("Files: %v", err)
		}
		if d := time.Since(start); d > payloadCheckTimeout {
			t.Fatalf("Files took %v", d)
		}
		close(p.release)
		others.Wait()
		time.Sleep(time.Second) // what Files left behind ends too
	})
}

// Nor does it wait for abuse-store when that is stuck, or for its turn to ask.
func TestPayloadVerdictIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, h, _ := serverWithTorrent(t, abuseOver(&fakeAbuseStore{slow: make(chan struct{})}, time.Minute))
		p := srv.s.providers[0].(meteredProvider).StoreProvider.(*fakeProvider)
		start := time.Now()
		var calls sync.WaitGroup
		for i := range 40 { // more than a lazymap runs at once
			h := h + strconv.Itoa(i)
			_, _ = p.PushDerived(context.Background(), DerivedFingerprint, h, fmt.Appendf(nil, "%064x\t1", i))
			calls.Go(func() {
				if err := srv.gatePayload(context.Background(), h, nil, log.NewEntry(log.StandardLogger()), time.Now()); err != nil {
					t.Errorf("gatePayload: %v", err)
				}
			})
		}
		calls.Wait()
		if d := time.Since(start); d > payloadCheckTimeout {
			t.Fatalf("the last call took %v", d)
		}
		time.Sleep(time.Second) // the lookups are over too, or the test panics
	})
}

// A read that hangs lifts the check for the calls that wait for it, not for
// the ones after them.
func TestPayloadCheckAfterAHungRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &fakeAbuse{byHash: map[string]bool{}, byDigest: map[string]bool{}}
		var reads atomic.Int32
		srv, p, h, raw := serverWithSlowStorage(t, a, func(what, _ string) bool {
			return what == string(DerivedFingerprint) && reads.Add(1) == 1
		})
		a.byDigest[digestOf(t, raw)] = true
		p.deaf = true
		if err := <-files(context.Background(), srv, h); err != nil {
			t.Fatalf("Files: %v", err)
		}
		if err := <-files(context.Background(), srv, h); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Files: code = %v (err %v), want PermissionDenied", status.Code(err), err)
		}
		close(p.release)
		time.Sleep(time.Second)
	})
}

// A lookup that waited out its time in the queue doesn't start.
func TestFingerprintLookupsDoNotPileUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, _, _, _ := serverWithSlowStorage(t, nil, func(string, string) bool { return true })
		start := time.Now()
		var stuck sync.WaitGroup
		for i := range 300 { // more than run at once
			stuck.Go(func() { _, _ = srv.s.Fingerprint(context.Background(), strconv.Itoa(i), buildFingerprint) })
		}
		stuck.Wait()
		if d := time.Since(start); d > fingerprintTimeout {
			t.Fatalf("the last lookup ended after %v", d)
		}
	})
}

// A torrent with no fingerprint to get still has its files listed. It being
// gone from storage is not held against it once it's back.
func TestPayloadNoFingerprintIsNotFatal(t *testing.T) {
	a := &fakeAbuse{byHash: map[string]bool{}, byDigest: map[string]bool{}}
	srv, h, raw := serverWithTorrent(t, a)
	p := srv.s.providers[0].(meteredProvider).StoreProvider.(*fakeProvider)
	if _, err := srv.manifest(context.Background(), h, log.NewEntry(log.StandardLogger()), time.Now()); err != nil {
		t.Fatal(err)
	}
	delete(p.torrents, h)
	for range 12 { // more than the miss limit
		if _, err := srv.Files(context.Background(), &pb.FilesRequest{InfoHash: h}); err != nil {
			t.Fatalf("Files: %v", err)
		}
	}
	if _, err := srv.s.Push(context.Background(), h, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.s.Touch(context.Background(), h); err != nil {
		t.Fatalf("Touch: %v", err)
	}
}

// NewAbuse returns a nil *Abuse when abuse checking is off. Storing that in an
// interface would give a non-nil interface holding a nil pointer, and every
// guard would sail past it into a nil dereference.
func TestNilAbuseStaysNil(t *testing.T) {
	srv := NewServer(NewStore([]StoreProvider{newFakeProvider("mem", true)}), nil, nil, nil)
	if srv.a != nil {
		t.Fatal("a nil *Abuse became a non-nil interface")
	}
}

// waitFor polls cond briefly. The fingerprint is persisted off the request
// path, so a test that asserted immediately would be racing the write.
func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}
