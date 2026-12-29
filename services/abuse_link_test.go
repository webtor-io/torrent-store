package services

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urfave/cli"
	as "github.com/webtor-io/abuse-store/proto"
	"google.golang.org/grpc"
)

// fakeAbuseStore answers Check like abuse-store: exists when the infohash or the
// hex of the fingerprint is banned. It records every request; bad counts
// fingerprints that are neither empty nor 32 bytes (abuse-store would ignore them).
type fakeAbuseStore struct {
	as.AbuseStoreClient
	mu     sync.Mutex
	banned map[string]bool
	err    error
	seen   []*as.CheckRequest
	bad    int
	slow   chan struct{} // when set, a Check waits for it, or for its caller to leave
}

func (f *fakeAbuseStore) Check(ctx context.Context, in *as.CheckRequest, _ ...grpc.CallOption) (*as.CheckReply, error) {
	if f.slow != nil {
		select {
		case <-f.slow:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, in)
	fp := in.GetFingerprint()
	if len(fp) != 0 && len(fp) != 32 {
		f.bad++
	}
	if f.err != nil {
		return nil, f.err
	}
	exists := f.banned[in.GetInfohash()] || (len(fp) > 0 && f.banned[hex.EncodeToString(fp)])
	return &as.CheckReply{Exists: exists}, nil
}

func (f *fakeAbuseStore) ban(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.banned[key] = true
}

// abuseOver is an Abuse whose client is already resolved to f.
func abuseOver(f *fakeAbuseStore, linkExpire time.Duration) *Abuse {
	ac := &AbuseClient{}
	ac.once.Do(func() { ac.cl = f })
	return newAbuse(ac, linkExpire)
}

// The verdict on a payload is shared by all its re-uploads. The caller that
// asked for it goes away, and the one that joined it still gets it.
func TestPayloadVerdictOutlivesTheFirstCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fp := bytes.Repeat([]byte{1}, 32)
		f := &fakeAbuseStore{banned: map[string]bool{hex.EncodeToString(fp): true}, slow: make(chan struct{})}
		a := abuseOver(f, time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		go func() { _, _ = a.CheckFingerprint(ctx, fp) }()
		synctest.Wait()
		res := make(chan error, 1)
		go func() {
			banned, err := a.CheckFingerprint(context.Background(), fp)
			if err == nil && !banned {
				err = errors.New("not banned")
			}
			res <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		close(f.slow)
		if err := <-res; err != nil {
			t.Fatal(err)
		}
	})
}

// A link verdict asks abuse-store about both arms at once, with the digest as
// raw bytes, and is cached under both: a clean answer for one version of an
// address is not reused for another whose second arm differs. Errors are not
// cached, so a refusal during an outage does not outlive it.
func TestAbuseLinkVerdict(t *testing.T) {
	h := strings.Repeat("ab", 20)
	fpA, fpB := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	f := &fakeAbuseStore{banned: map[string]bool{}}
	// 1s, not less: step 2 must land inside the entry's life under -race.
	a := abuseOver(f, time.Second)

	// 1. A clean verdict; the request carries both arms, the digest raw.
	if banned, err := a.Link(ctx, h, fpA); banned || err != nil {
		t.Fatalf("step 1: Link = %v, %v; want false, nil", banned, err)
	}
	last := f.seen[len(f.seen)-1]
	if last.GetInfohash() != h || !bytes.Equal(last.GetFingerprint(), fpA) || len(last.GetFingerprint()) != 32 {
		t.Fatalf("step 1: request = {%q, %x}; want {%q, %x} as 32 raw bytes", last.GetInfohash(), last.GetFingerprint(), h, fpA)
	}
	if f.bad != 0 {
		t.Fatalf("step 1: %d fingerprints abuse-store would ignore", f.bad)
	}

	// 2. Another second arm is another entry; the first stays cached.
	f.ban(hex.EncodeToString(fpB))
	if banned, err := a.Link(ctx, h, fpB); !banned || err != nil {
		t.Fatalf("step 2: Link(fpB) = %v, %v; want true, nil", banned, err)
	}
	n := len(f.seen)
	if banned, err := a.Link(ctx, h, fpA); banned || err != nil {
		t.Fatalf("step 2: Link(fpA) = %v, %v; want the cached false", banned, err)
	}
	if len(f.seen) != n {
		t.Fatalf("step 2: Link(fpA) asked abuse-store again (%d requests, want %d)", len(f.seen), n)
	}

	// 3. The entry expires and the new ban is seen.
	f.ban(h)
	time.Sleep(1200 * time.Millisecond)
	if banned, err := a.Link(ctx, h, fpA); !banned || err != nil {
		t.Fatalf("step 3: Link = %v, %v; want true after expiry", banned, err)
	}

	// 4. An error is not cached.
	h2 := strings.Repeat("cd", 20)
	f.err = errors.New("down")
	if _, err := a.Link(ctx, h2, nil); err == nil {
		t.Fatal("step 4: Link with abuse-store down returned no error")
	}
	f.err = nil
	n = len(f.seen)
	if banned, err := a.Link(ctx, h2, nil); banned || err != nil {
		t.Fatalf("step 4: Link after recovery = %v, %v; want false, nil", banned, err)
	}
	if len(f.seen) != n+1 {
		t.Fatalf("step 4: the error was served from cache (%d requests, want %d)", len(f.seen), n+1)
	}

	// 5. Production builds the link map with the 30s of № 13 (b).
	if linkVerdictExpire != 30*time.Second {
		t.Fatalf("step 5: linkVerdictExpire = %v, want 30s", linkVerdictExpire)
	}
	set := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	for _, fl := range RegisterAbuseFlags(nil) {
		fl.Apply(set)
	}
	if err := set.Parse([]string{"--" + AbuseUseFlag}); err != nil {
		t.Fatal(err)
	}
	prod := NewAbuse(cli.NewContext(nil, set, nil), &AbuseClient{})
	if prod == nil {
		t.Fatal("step 5: NewAbuse with --use-abuse returned nil")
	}
	if prod.linkExpire != linkVerdictExpire {
		t.Fatalf("step 5: NewAbuse linkExpire = %v, want %v", prod.linkExpire, linkVerdictExpire)
	}
}
