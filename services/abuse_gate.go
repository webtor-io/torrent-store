package services

import (
	"context"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Blocking policy lives here, in two arms.
//
//   - gateInfoHash — the hard legal gate (CSAM etc.). Runs before any bytes
//     are fetched, and a lookup failure fails the request: when the oracle is
//     unreachable we refuse rather than risk serving what we were told to
//     block.
//
//   - gatePayload — coverage of re-uploads. Republishing one payload under a
//     new name produces a new infoHash and walks straight past the
//     per-infoHash check; the content fingerprint catches it. Soft by design:
//     the hard gate has already run, and taking the service down when this
//     lookup is flaky would be the worse trade. With the torrent in hand
//     (pt != nil) the fingerprint is derived and cached on the spot; without
//     it, the cached one is used, or derived from the stored torrent. Until
//     December 2026 a torrent without a cached one passed: deriving costs
//     Files a pull and a parse (its median went from 11 to 28 ms when it did
//     that), but it listed the files of blocked payloads until something
//     else derived their fingerprint.
//
// Per-RPC matrix. A row that skips an arm is a DECISION, not an omission:
//
//	RPC          infoHash  payload            why the row looks like this
//	Push         yes       yes (from bytes)   refuse at ingest, never store
//	Pull         yes       yes (from bytes)   the .torrent that enables downloading
//	Files        yes       yes (derived if    lists names, so a blocked payload
//	                       not cached)        is refused on the first call too
//	Fingerprint  yes       no                 consumers are abuse tooling; the
//	                                          fingerprint of a payload-blocked
//	                                          torrent is exactly what they ask for
//	Touch        private   no                 refreshes storage TTL; serving is
//	                                          gated at Pull/Files. A Caller that
//	                                          is not internal reads the manifest
//	                                          (stoplist applied at its build);
//	                                          on a private torrent the infoHash
//	                                          arm runs before the record is read
//
// A link id (links.Is, in any case) has its own rows; links.go runs them
// (gateLink). Every arm there is hard: a link is never served on an
// unanswered check.
//
//	RPC on a link id  arms                         why
//	PushLink          id, fp, sk, fph, past        refuse at ingest; a new version
//	                  versions of sk, stoplist,    of a banned address stays closed
//	                  host
//	PullLink, Files   id (before the read), fp,    the reads that serve a link;
//	                  sk, fph, stoplist, host      Files is its one-file manifest
//	Touch             no                           refreshes storage TTL, as for a
//	                                               torrent; serving is gated by
//	                                               the reads
//	Pull,             link_class before any arm    a link id is no torrent; the
//	Fingerprint                                    seeder reads PermissionDenied
//	                                               and does not go to Vault
//
// id and fp go in one Check, sk and fph in another (Abuse.Link).
//
// Covered by TestAbuseGateMatrix — an RPC dropping out of its row turns a
// test red, not an audit finding.

// gateInfoHash refuses a torrent whose own infoHash is blocked.
func (s *Server) gateInfoHash(ctx context.Context, h string, hLog *log.Entry, t time.Time) error {
	if s.a == nil {
		return nil
	}
	abused, err := s.a.Get(ctx, h)
	if err != nil {
		hLog.WithField("duration", time.Since(t)).WithError(err).Error("failed to check abuse")
		return errors.Wrapf(err, "failed to check abuse infoHash=%v", h)
	}
	if abused {
		hLog.WithField("duration", time.Since(t)).Warn("abused")
		return status.Errorf(codes.PermissionDenied, "restricted by the rightholder infoHash=%v", h)
	}
	return nil
}

// payloadCheckTimeout is what a call waits for a fingerprint, and then for the
// verdict on it, at most: it can go on without them.
const payloadCheckTimeout = 3 * time.Second

// soon returns what f does, if that takes payloadCheckTimeout at most. The
// limit is on the wait itself: f may queue, and a stuck Redis answers no
// sooner than its own read timeout, whatever the context says.
func soon[T any](ctx context.Context, f func(ctx context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, payloadCheckTimeout)
	defer cancel()
	type result struct {
		val T
		err error
	}
	res := make(chan result, 1)
	go func() {
		val, err := f(ctx)
		res <- result{val, err}
	}()
	select {
	case r := <-res:
		return r.val, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// gatePayload refuses a torrent whose PAYLOAD is blocked under another
// infoHash. pt != nil means the torrent bytes are in hand: the fingerprint is
// derived directly and persisted for the read paths.
func (s *Server) gatePayload(ctx context.Context, h string, pt *parsedTorrent, hLog *log.Entry, t time.Time) error {
	if s.a == nil {
		return nil
	}
	var blob []byte
	if pt != nil {
		var err error
		blob, err = buildFingerprintParsed(pt)
		if err != nil {
			hLog.WithField("duration", time.Since(t)).WithError(err).Warn("failed to derive fingerprint, skipping payload check")
			return nil
		}
		s.s.CacheFingerprint(context.WithoutCancel(ctx), h, blob)
	} else {
		var err error
		blob, err = soon(ctx, func(ctx context.Context) ([]byte, error) {
			return s.s.Fingerprint(ctx, h, buildFingerprint)
		})
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			// The next call starts a read of its own, not joins the stuck one.
			s.s.fingerprintm.Drop(h)
		}
		if err != nil {
			hLog.WithField("duration", time.Since(t)).WithError(err).Warn("failed to get fingerprint, skipping payload check")
			return nil
		}
	}
	digest := fingerprintDigest(blob)
	if len(digest) == 0 {
		return nil
	}
	blocked, err := soon(ctx, func(ctx context.Context) (bool, error) {
		return s.a.CheckFingerprint(ctx, digest)
	})
	if err != nil {
		hLog.WithField("duration", time.Since(t)).WithError(err).Warn("failed to check payload abuse, skipping")
		return nil
	}
	if blocked {
		hLog.WithField("duration", time.Since(t)).Warn("payload abused under another infoHash")
		return status.Errorf(codes.PermissionDenied, "restricted by the rightholder infoHash=%v", h)
	}
	return nil
}
