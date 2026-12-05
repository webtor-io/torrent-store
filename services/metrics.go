package services

import (
	"context"
	"errors"
	"strconv"
	"time"

	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Backend op outcomes. not_found is the normal answer from an upper tier
// that simply does not hold the torrent yet — the tier walk is built on it —
// so it must not be folded into error, or every cold pull would look like a
// Redis incident.
const (
	outcomeOK       = "ok"
	outcomeNotFound = "not_found"
	outcomeError    = "error"
)

// Manifest cache results, see getOrBuildDerived.
const (
	manifestHit     = "hit"     // a tier held a manifest and the caller accepted it
	manifestBuilt   = "built"   // no tier held one; built from the .torrent
	manifestRebuilt = "rebuilt" // a tier held one, the caller rejected it (stale stamp)
)

// Push outcomes, see Server.Push. Under private="true" every write is
// info-only: kept is a push onto a copy that already is, merged a push that
// cleared a copy stored with lists before records. blind is a write over a
// copy that could not be merged. stripped is a private push that carried
// announce lists; it stands for stored, merged or kept, never for blind.
//
// "Write requested" is all the metric can say: Store.Push goes through pushm,
// which shares one in-flight write per infohash and answers a repeat from
// cache for five minutes, so a requested write can be coalesced into another
// push's or skipped. These count requests, not provider writes.
const (
	pushStored    = "stored"    // no stored copy found; a write of the incoming torrent was requested
	pushMerged    = "merged"    // the merge changed the stored copy (public: lists grew; private: lists cleared); a write was requested
	pushKept      = "kept"      // the stored copy stays as it was; no write
	pushStripped  = "stripped"  // private: announce lists the bytes carried were not stored
	pushBlind     = "blind"     // the stored copy could not be read or merged; a write of the incoming torrent as-is was requested
	pushRefused   = "refused"   // PermissionDenied, or a refusal carrying ErrorInfo: stoplist, infohash or payload ban, private record checks
	pushMalformed = "malformed" // InvalidArgument without ErrorInfo: info dict failed geometry validation, or a Caller's uid or source is malformed
	pushError     = outcomeError
)

// Link gate outcomes, one per PushLink, PullLink or Files call on a link id
// that reached a verdict: a NotFound or Unavailable before one is not counted.
const (
	linkAllowed    = "allowed"
	linkBanned     = "banned"      // abuse-store holds a ban on the id, fp, sk or a past version of sk
	linkStoplist   = "stoplist"    // the name hit the stoplist
	linkHostDenied = "host_denied" // LINK_DENY_HOSTS
	linkInvalid    = "invalid"     // the descriptor or the id failed links.Parse, links.Verify or links.Is
	linkError      = outcomeError  // abuse-store did not answer
)

var (
	// grpcMetrics is the standard gRPC server instrumentation
	// (grpc_server_started_total, grpc_server_handled_total{grpc_code},
	// grpc_server_handling_seconds, msg counters), registered once on the
	// default registry that cs.NewProm already serves on /metrics.
	//
	// Bucket ceiling of 30s, not the 10s default: Pull answered from S3 is
	// the slow tail, and the graceful-stop budget is 15s — the histogram
	// has to resolve past both to show a stalled tier instead of clipping
	// into +Inf.
	grpcMetrics = grpcprom.NewServerMetrics(
		grpcprom.WithServerHandlingTimeHistogram(
			grpcprom.WithHistogramBuckets([]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}),
		),
	)

	// backendOpsTotal counts calls into each storage tier by operation and
	// outcome. The backend label is the provider's own Name() (badger,
	// redis, s3); op is the interface method, with derived reads/writes
	// suffixed by kind, so the set is fixed by the code, not the traffic.
	// kind is the Store the call came from (torrent, link): both walk the
	// same tiers, and only the label tells whose miss rate a panel shows.
	backendOpsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "torrent_store_backend_ops_total",
		Help: "Calls into a storage tier, by backend, operation, outcome (ok, not_found, error) and store kind (torrent, link).",
	}, []string{"backend", "op", "outcome", "kind"})

	// backendOpSeconds is the latency of the same calls. Buckets reach 10s:
	// the HTTP client behind S3 times out at 10s, so anything past that is
	// the timeout itself.
	backendOpSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "torrent_store_backend_op_seconds",
		Help:    "Latency of calls into a storage tier, by backend and operation.",
		Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"backend", "op"})

	// manifestTotal counts how each manifest request was answered once it
	// reached the tiers. The in-process map in front of them singleflights
	// and holds a manifest for 5 minutes, so this is the rate of tier
	// lookups, not of Files RPCs. A rebuilt spike after a stoplist change
	// is expected; a rebuilt baseline is a stamp bug.
	manifestTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "torrent_store_manifest_total",
		Help: "Manifest cache results at the tier layer: hit, built (miss), rebuilt (cached blob rejected).",
	}, []string{"result"})

	// pushTotal counts Push calls by the BEP-27 private flag and what Push
	// did with the torrent. A torrent that does not parse has no flag and is
	// not counted; it shows in grpc_server_handled_total as InvalidArgument.
	pushTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "torrent_store_push_total",
		Help: "Push calls whose torrent parsed, dry_run aside, by private flag and outcome (stored, merged, kept, stripped, blind, refused, malformed, error).",
	}, []string{"private", "outcome"})

	// linkGateTotal counts the gate verdicts on link ids, see the link outcomes.
	linkGateTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "torrent_store_link_gate_total",
		Help: "Gate verdicts of PushLink, PullLink and Files on a link id, by outcome (allowed, banned, stoplist, host_denied, invalid, error).",
	}, []string{"outcome"})

	// privateAccessTotal counts Server.access: caller legacy (no Caller),
	// internal or uid. A malformed uid or hash is refused before it and
	// not counted.
	privateAccessTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "torrent_store_private_access_total",
		Help: "Access decisions on private torrents by caller class and outcome.",
	}, []string{"caller", "outcome"})
)

func init() {
	// promauto registered the vectors above; the gRPC collector is a plain
	// Collector and has to be registered by hand.
	prometheus.MustRegister(grpcMetrics)
	// Phase 3 is judged on stripped private pushes: the series exists at 0.
	pushTotal.WithLabelValues("true", pushStripped)
	// Read by the phase gates (legacy) and PrivateRecordsBad (unreadable);
	// the failed lookups so that increase() sees their first event.
	privateAccessTotal.WithLabelValues("legacy", "sign_in")
	for _, o := range []string{"unreadable", "unavailable", "canceled", "timeout"} {
		privateAccessTotal.WithLabelValues("uid", o)
	}
	for _, o := range []string{linkAllowed, linkBanned, linkStoplist, linkHostDenied, linkInvalid, linkError} {
		linkGateTotal.WithLabelValues(o)
	}
}

// opOutcome maps a provider call result onto a metric label.
func opOutcome(err error) string {
	switch {
	case err == nil:
		return outcomeOK
	case errors.Is(err, ErrNotFound):
		return outcomeNotFound
	}
	return outcomeError
}

// countPush records a finished Push. A refusal or a failure overrides the
// write outcome Push had reached. A refusal carrying our ErrorInfo is refused
// whatever its code; otherwise the code the caller gets decides. So, dry_run
// pushes aside (never counted), refused matches
// grpc_server_handled_total{grpc_method="Push"} for PermissionDenied plus the
// private refusals, and malformed matches it for InvalidArgument less the
// private refusals and the torrents that did not parse.
func countPush(private bool, outcome string, err error) {
	switch {
	case err == nil:
	case refusalReason(err) != "", status.Code(err) == codes.PermissionDenied:
		outcome = pushRefused
	case status.Code(err) == codes.InvalidArgument:
		outcome = pushMalformed
	default:
		outcome = pushError
	}
	pushTotal.WithLabelValues(strconv.FormatBool(private), outcome).Inc()
}

// meteredProvider is a StoreProvider that records every call into the one
// it wraps. Wrapping at the interface is what keeps the Store's tier walk
// untouched: push, pull, touch, backfill and derived caching all reach a
// provider through these five methods, so one wrapper covers every path
// without a timer at each call site.
type meteredProvider struct {
	StoreProvider
	kind string
}

// meterProviders wraps each provider so its calls are counted and timed
// under the kind of the Store that owns them.
func meterProviders(kind string, providers []StoreProvider) []StoreProvider {
	out := make([]StoreProvider, 0, len(providers))
	for _, p := range providers {
		out = append(out, meteredProvider{p, kind})
	}
	return out
}

func (m meteredProvider) observe(op string, start time.Time, err error) {
	backend := m.Name()
	backendOpSeconds.WithLabelValues(backend, op).Observe(time.Since(start).Seconds())
	backendOpsTotal.WithLabelValues(backend, op, opOutcome(err), m.kind).Inc()
}

func (m meteredProvider) Push(ctx context.Context, h string, torrent []byte) (ok bool, err error) {
	start := time.Now()
	defer func() { m.observe("push", start, err) }()
	return m.StoreProvider.Push(ctx, h, torrent)
}

func (m meteredProvider) Pull(ctx context.Context, h string) (torrent []byte, err error) {
	start := time.Now()
	defer func() { m.observe("pull", start, err) }()
	return m.StoreProvider.Pull(ctx, h)
}

func (m meteredProvider) Touch(ctx context.Context, h string) (ok bool, err error) {
	start := time.Now()
	defer func() { m.observe("touch", start, err) }()
	return m.StoreProvider.Touch(ctx, h)
}

func (m meteredProvider) PushDerived(ctx context.Context, kind DerivedKind, h string, blob []byte) (ok bool, err error) {
	start := time.Now()
	defer func() { m.observe("push_"+string(kind), start, err) }()
	return m.StoreProvider.PushDerived(ctx, kind, h, blob)
}

func (m meteredProvider) PullDerived(ctx context.Context, kind DerivedKind, h string) (blob []byte, err error) {
	start := time.Now()
	defer func() { m.observe("pull_"+string(kind), start, err) }()
	return m.StoreProvider.PullDerived(ctx, kind, h)
}
