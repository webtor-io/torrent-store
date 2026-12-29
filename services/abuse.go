package services

import (
	"context"
	"encoding/hex"
	"time"

	"github.com/pkg/errors"
	"github.com/urfave/cli"
	as "github.com/webtor-io/abuse-store/proto"
	"github.com/webtor-io/lazymap"
)

const (
	AbuseUseFlag = "use-abuse"
)

func RegisterAbuseFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.BoolFlag{
			Name:   AbuseUseFlag,
			Usage:  "use abuse",
			EnvVar: "USE_ABUSE",
		},
	)
}

var (
	ErrAbuse = errors.New("store: torrent abused")
)

// linkVerdictExpire is how long a link verdict is cached (№ 13 (b)): a ban
// of a link reaches its bytes within a minute as the 30s of this map plus the
// 30s of link-seeder's LinkStoreMap. Keyed by both arms: a clean answer for
// sk with version A's fph says nothing about version B.
const linkVerdictExpire = 30 * time.Second

// Abuse caches the blocking oracle's answers: a minute for torrents,
// linkExpire for links. The caches are named fields rather than an embedded
// LazyMap so their Drop/Keys/Len do not leak into Abuse's API.
type Abuse struct {
	cache      *lazymap.LazyMap[bool]
	links      *lazymap.LazyMap[bool]
	linkExpire time.Duration // kept: lazymap does not report its own
	cl         *AbuseClient
}

func NewAbuse(c *cli.Context, cl *AbuseClient) *Abuse {
	if !c.Bool(AbuseUseFlag) {
		return nil
	}
	return newAbuse(cl, linkVerdictExpire)
}

func newAbuse(cl *AbuseClient, linkExpire time.Duration) *Abuse {
	return &Abuse{
		cl: cl,
		cache: lazymap.New[bool](&lazymap.Config{
			Expire:      time.Minute,
			StoreErrors: false,
		}),
		links: lazymap.New[bool](&lazymap.Config{
			Expire:      linkExpire,
			StoreErrors: false,
		}),
		linkExpire: linkExpire,
	}
}

// Link reports whether abuse-store holds a ban on either arm: h (a link ID or
// source key) or fp (a raw 32-byte digest; empty asks about h alone). One
// Check carries both, so a link costs one round trip per verdict.
func (s *Abuse) Link(ctx context.Context, h string, fp []byte) (bool, error) {
	return s.links.Get(h+"|"+hex.EncodeToString(fp), func() (bool, error) {
		cl, err := s.cl.Get()
		if err != nil {
			return false, err
		}
		r, err := cl.Check(ctx, &as.CheckRequest{Infohash: h, Fingerprint: fp})
		if err != nil {
			return false, err
		}
		return r.GetExists(), nil
	})
}

// CheckFingerprint reports whether this content fingerprint belongs to blocked
// material — that is, whether this payload is blocked under some OTHER
// infohash we have never been told about.
//
// Cached by the fingerprint itself rather than by infoHash, so every re-upload
// of one payload shares a single cache entry and a single lookup. That's why
// the lookup doesn't end with the caller that started it: gatePayload lets a
// torrent through on an error, and would for the others too.
func (s *Abuse) CheckFingerprint(ctx context.Context, fp []byte) (bool, error) {
	if len(fp) == 0 {
		return false, nil
	}
	// Before the wait for a turn, so that a lookup out of time doesn't start.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), payloadCheckTimeout)
	defer cancel()
	return s.cache.Get("fp:"+hex.EncodeToString(fp), func() (bool, error) {
		cl, err := s.cl.Get()
		if err != nil {
			return false, err
		}
		// Infohash deliberately empty: the caller has already checked it, and
		// leaving it out keeps this entry shared across every copy.
		r, err := cl.Check(ctx, &as.CheckRequest{Fingerprint: fp})
		if err != nil {
			return false, err
		}
		return r.GetExists(), nil
	})
}

func (s *Abuse) Get(ctx context.Context, h string) (bool, error) {
	return s.cache.Get(h, func() (bool, error) {
		cl, err := s.cl.Get()
		if err != nil {
			return false, err
		}
		r, err := cl.Check(ctx, &as.CheckRequest{Infohash: h})
		if err != nil {
			return false, err
		}
		if r.GetExists() {
			return true, nil
		}
		return false, nil
	})
}
