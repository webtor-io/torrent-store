package services

import (
	"bytes"
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	"github.com/webtor-io/torrent-store/links"
	pb "github.com/webtor-io/torrent-store/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Links: an immutable descriptor (links.Descriptor) under a link id, in every
// tier as link/<id>, and an empty marker link-src/<sk>/<id> in raw S3 per
// version of an address. The address never reaches a log line or a status
// text: it may carry a secret, so only id, sk, method and outcome do.

// maxLinkVersions is how many past versions of sk PushLink asks abuse-store
// about, linkVersionBatch at a time; an address with more is refused as
// banned (S3). A ban of sk itself closes every version without them.
const (
	maxLinkVersions  = 200
	linkVersionBatch = 20
)

const msgLinksOff = "links are not set up on this server"

// Refusals of link ids that carry ErrorInfo. A ban and the stoplist carry
// none, as for a torrent. host_denied is one reason for PushLink, PullLink and
// Files: rest-api answers it with link_door, "links are off", and the text
// says so rather than "blocked".
const (
	reasonLinkClass  = "link_class"
	reasonHostDenied = "host_denied"
	msgLinkClass     = "a link id is not a torrent: use PullLink"
	msgHostDenied    = "links of this host are turned off"
)

// LinkDenyHostsFileFlag names the file of LINK_DENY_HOSTS.
const LinkDenyHostsFileFlag = "link-deny-hosts-file"

// RegisterLinkFlags adds the flags of links.
func RegisterLinkFlags(f []cli.Flag) []cli.Flag {
	return append(f, cli.StringFlag{
		Name:   LinkDenyHostsFileFlag,
		EnvVar: "LINK_DENY_HOSTS_FILE",
		Usage:  "file of hosts whose links are refused (key LINK_DENY_HOSTS of ConfigMap links), re-read every 30s; * refuses every link",
	})
}

// linkID is the link id an infohash field carries, in lower case; "" when it
// carries none. Callers send ids in any case.
func linkID(h string) string {
	if id := strings.ToLower(h); links.Is(id) {
		return id
	}
	return ""
}

// refuseLinkClass answers a torrent RPC that is no use on a link id: Pull and
// Fingerprint, before any gate. The seeder reads PermissionDenied as a refusal
// and does not go on to Vault.
func refuseLinkClass(id string) error {
	return refusal(codes.PermissionDenied, reasonLinkClass, msgLinkClass+" id="+id)
}

// LinkKey is the tier key of a link descriptor. The "/" keeps it apart from
// the bare infohash keys and out of S3.ListRoot.
func LinkKey(id string) string { return "link/" + id }

func linkSrcPrefix(sk string) string { return "link-src/" + sk + "/" }

// LinkVersions lists the link ids marked under sk, in key order; a key that
// is not a link id is skipped.
func LinkVersions(ctx context.Context, obj RecordObjects, sk string) ([]string, error) {
	prefix := linkSrcPrefix(sk)
	keys, err := obj.ListObjects(ctx, prefix)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, k := range keys {
		if id := strings.TrimPrefix(k, prefix); links.Is(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// SetLinks gives the server its link store and raw S3 (nil without S3) and
// logs a line per dependency that shapes links; without S3, the last tier and
// how long a descriptor lives there. The abuse oracle is read
// here, so it is set before.
func (s *Server) SetLinks(ls *Store, obj RecordObjects) {
	s.ls, s.lobj = ls, obj
	if s.a == nil {
		log.Info("link bans: off, abuse-store is not configured")
	} else {
		log.Info("link bans: on")
	}
	if obj == nil && len(ls.providers) > 0 {
		last := ls.providers[len(ls.providers)-1]
		if m, ok := last.(meteredProvider); ok {
			last = m.StoreProvider
		}
		if e, ok := last.(Expirer); ok {
			log.Infof("links: descriptors live in %s for %v, S3 is not configured", last.Name(), e.Expire())
		} else {
			log.Infof("links: descriptors live in %s, S3 is not configured", last.Name())
		}
	}
}

// Expirer is a tier whose records expire (Badger, Redis): Expire is their
// TTL.
type Expirer interface {
	Expire() time.Duration
}

// SetDenyHosts gives the server its LINK_DENY_HOSTS file (nil: no host is
// denied) and logs the line of that dependency.
func (s *Server) SetDenyHosts(d *links.DenyFile) {
	s.deny = d
	if d == nil {
		log.Info("link deny hosts: off, LINK_DENY_HOSTS_FILE is not set")
	} else {
		log.Infof("link deny hosts: %s, re-read every %v", d.Path(), links.DenyReload)
	}
}

// PushLink stores a descriptor under its id once the gates pass. The first
// record of an id is the last: other bytes under a stored id are AlreadyExists.
func (s *Server) PushLink(ctx context.Context, in *pb.PushLinkRequest) (*pb.PushLinkReply, error) {
	if s.ls == nil {
		return nil, status.Error(codes.Unavailable, msgLinksOff)
	}
	b := in.GetDescriptor_()
	d, err := links.Parse(b)
	if err == nil {
		err = links.Verify(d.ID(), d)
	}
	if err != nil {
		linkGateTotal.WithLabelValues(linkInvalid).Inc()
		log.WithField("method", "push_link").WithField("source", in.GetSource()).WithError(err).Warn("invalid link descriptor")
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	id := d.ID()
	hLog := log.WithField("id", id).WithField("method", "push_link").WithField("source", in.GetSource())
	hLog.Info("push link request")
	if err = s.gateLink(ctx, d, id, true, hLog); err != nil {
		return nil, err
	}
	// The last tier: written first and shared by every pod.
	stored, err := s.ls.pullDurable(ctx, LinkKey(id))
	outcome := "existing"
	switch {
	case err == nil && !bytes.Equal(stored, b):
		hLog.Info("another descriptor is stored under the id")
		return nil, status.Errorf(codes.AlreadyExists, "another descriptor is stored id=%s", id)
	case err == nil:
	case errors.Is(err, ErrNotFound):
		outcome = "created"
	default:
		hLog.WithError(err).Warn("failed to read link")
		return nil, status.Errorf(codes.Unavailable, "failed to read link id=%s", id)
	}
	// The marker goes first and again on a repeat: a marker without a record
	// costs a ban lookup, a record without one is a version no later PushLink
	// of its address checks.
	if s.lobj != nil {
		if err = s.lobj.PutObject(ctx, linkSrcPrefix(d.SK)+id, nil); err != nil {
			hLog.WithError(err).Warn("failed to mark link version")
			return nil, status.Errorf(codes.Unavailable, "failed to mark link version id=%s", id)
		}
	}
	if outcome == "created" {
		// push, not Push: pushm would answer a repeat from its 5-minute cache.
		if _, err = s.ls.push(ctx, LinkKey(id), b); err != nil {
			hLog.WithError(err).Warn("failed to push link")
			return nil, status.Errorf(codes.Unavailable, "failed to push link id=%s", id)
		}
	}
	hLog.WithField("outcome", outcome).Info("link pushed")
	return &pb.PushLinkReply{Id: id, Outcome: outcome}, nil
}

// PullLink returns the descriptor of a link id after the gates.
func (s *Server) PullLink(ctx context.Context, in *pb.PullLinkRequest) (*pb.PullLinkReply, error) {
	id := in.GetId()
	if !links.Is(id) {
		linkGateTotal.WithLabelValues(linkInvalid).Inc()
		return nil, status.Error(codes.InvalidArgument, "not a link id")
	}
	hLog := log.WithField("id", id).WithField("method", "pull_link")
	hLog.Info("pull link request")
	d, b, err := s.readLink(ctx, id, hLog)
	if err != nil {
		return nil, err
	}
	if err = s.gateLink(ctx, d, id, false, hLog); err != nil {
		return nil, err
	}
	hLog.Info("sending link")
	return &pb.PullLinkReply{Descriptor_: b}, nil
}

// LookupLinks lists every version marked under a source key.
func (s *Server) LookupLinks(ctx context.Context, in *pb.LookupLinksRequest) (*pb.LookupLinksReply, error) {
	sk := in.GetSourceKey()
	if !validID(sk) {
		return nil, status.Error(codes.InvalidArgument, "source_key must be 40 hex digits in lower case")
	}
	hLog := log.WithField("sk", sk).WithField("method", "lookup_links")
	hLog.Info("lookup links request")
	if s.lobj == nil {
		return nil, status.Error(codes.Unavailable, "link versions need S3 (USE_S3)")
	}
	ids, err := LinkVersions(ctx, s.lobj, sk)
	if err != nil {
		hLog.WithError(err).Warn("failed to list link versions")
		return nil, status.Errorf(codes.Unavailable, "failed to list link versions sk=%s", sk)
	}
	hLog.WithField("ids", len(ids)).Info("sending link versions")
	return &pb.LookupLinksReply{Ids: ids}, nil
}

// filesOfLink is Files of a link id: the manifest of a link is its descriptor,
// one file, behind the same gates as PullLink.
func (s *Server) filesOfLink(ctx context.Context, id string) (*pb.FilesReply, error) {
	hLog := log.WithField("id", id).WithField("method", "files")
	hLog.Info("files of link request")
	d, _, err := s.readLink(ctx, id, hLog)
	if err != nil {
		return nil, err
	}
	if err = s.gateLink(ctx, d, id, false, hLog); err != nil {
		return nil, err
	}
	hLog.Info("sending files of link")
	return &pb.FilesReply{
		Name:    d.Name,
		Files:   []*pb.FileInfo{{Path: []string{d.Name}, Length: d.Size}},
		Private: proto.Bool(false),
		Link:    &pb.LinkInfo{Kind: d.K, Host: d.Host(), Fp: d.FP, Fph: d.HostFP(), Secure: d.Secure(), Strong: links.Strong(d.ETag), Desc: d.Desc},
	}, nil
}

// touchLink is Touch of a link id: it refreshes the storage TTL and runs no
// gate, as for a torrent; serving is gated by PullLink and Files.
func (s *Server) touchLink(ctx context.Context, id string, c *pb.Caller) (*pb.TouchReply, error) {
	hLog := log.WithField("id", id).WithField("method", "touch")
	hLog.Info("touch link request")
	if s.ls == nil {
		return nil, status.Error(codes.Unavailable, msgLinksOff)
	}
	_, err := s.ls.Touch(ctx, LinkKey(id))
	if errors.Is(err, ErrNotFound) {
		hLog.Info("link not found")
		return nil, status.Errorf(codes.NotFound, "unable to find link id=%s", id)
	}
	if err != nil {
		hLog.WithError(err).Warn("failed to touch link")
		return nil, status.Errorf(codes.Unavailable, "failed to touch link id=%s", id)
	}
	reply := &pb.TouchReply{}
	if c != nil {
		reply.Access = "allowed"
	}
	return reply, nil
}

// readLink reads the descriptor of a link id for PullLink and Files. The ban
// of the id is asked before the read, as gateInfoHash is before a torrent's,
// and the stored bytes are verified again, not trusted.
func (s *Server) readLink(ctx context.Context, id string, hLog *log.Entry) (*links.Descriptor, []byte, error) {
	if s.ls == nil {
		return nil, nil, status.Error(codes.Unavailable, msgLinksOff)
	}
	if o, err := s.askLink(ctx, id, nil, id, hLog); err != nil {
		linkGateTotal.WithLabelValues(o).Inc()
		return nil, nil, err
	}
	b, err := s.ls.Pull(ctx, LinkKey(id))
	if errors.Is(err, ErrNotFound) {
		hLog.Info("link not found")
		return nil, nil, status.Errorf(codes.NotFound, "unable to find link id=%s", id)
	}
	if err != nil {
		hLog.WithError(err).Warn("failed to pull link")
		return nil, nil, status.Errorf(codes.Unavailable, "failed to pull link id=%s", id)
	}
	d, err := links.Parse(b)
	if err == nil {
		err = links.Verify(id, d)
	}
	if err != nil {
		linkGateTotal.WithLabelValues(linkInvalid).Inc()
		hLog.WithError(err).Error("stored link descriptor is invalid")
		// Internal, not InvalidArgument: the caller sent a valid id, the
		// record is ours, and TorrentStoreErrors does not count the latter.
		return nil, nil, status.Error(codes.Internal, err.Error())
	}
	return d, b, nil
}

// gateLink runs the gates on a verified descriptor of id, every one hard:
// bans of id with fp and of sk with fph; with past, of every past version of
// sk, refused as banned past maxLinkVersions (a new version of a banned
// address stays closed); then
// the stoplist on the name and, for a clip, the description; then
// LINK_DENY_HOSTS on the host. One verdict is
// counted, none when the versions could not be listed.
func (s *Server) gateLink(ctx context.Context, d *links.Descriptor, id string, past bool, hLog *log.Entry) (err error) {
	outcome := linkAllowed
	defer func() {
		if outcome != "" {
			linkGateTotal.WithLabelValues(outcome).Inc()
		}
	}()
	// Verify checked fp is 64 hex, and fph is a sha256 hex; abuse-store
	// compares raw bytes only.
	fp, _ := hex.DecodeString(d.FP)
	fph, _ := hex.DecodeString(d.HostFP())
	if outcome, err = s.askLink(ctx, id, fp, id, hLog); err != nil {
		return err
	}
	if outcome, err = s.askLink(ctx, d.SK, fph, id, hLog); err != nil {
		return err
	}
	if past && s.a != nil && s.lobj != nil {
		ids, lerr := LinkVersions(ctx, s.lobj, d.SK)
		if lerr != nil {
			outcome = ""
			hLog.WithError(lerr).Warn("failed to list link versions")
			return status.Errorf(codes.Unavailable, "failed to list link versions id=%s", id)
		}
		ids = slices.DeleteFunc(ids, func(p string) bool { return p == id })
		// Key order is random: a cut would let a source with many versions
		// hide a banned one past it.
		if len(ids) > maxLinkVersions {
			outcome = linkBanned
			hLog.WithField("versions", len(ids)).Warn("too many past versions of the address to check, refused as banned")
			return status.Errorf(codes.PermissionDenied, "restricted by the rightholder id=%s", id)
		}
		for batch := range slices.Chunk(ids, linkVersionBatch) {
			if outcome, err = s.askLinks(ctx, batch, id, hLog); err != nil {
				return err
			}
		}
	}
	if s.sl != nil {
		if cr := s.sl.checkData(stoplistTexts(d)); cr.Found {
			outcome = linkStoplist
			hLog.WithField("rule", ruleLabel(cr)).Warn("link found in stoplist")
			return status.Errorf(codes.PermissionDenied, "found in stoplist id=%s", id)
		}
	}
	// The host stays out of the log line, as the address does.
	if s.deny.Denies(d.Host()) {
		outcome = linkHostDenied
		hLog.Warn("links of the host are turned off")
		return refusal(codes.PermissionDenied, reasonHostDenied, msgHostDenied+" id="+id)
	}
	return nil
}

// stoplistTexts is what the stoplist reads of d: its name, and a clip's
// description when it has one. A direct link has none, so its check stays on
// the one-string path.
func stoplistTexts(d *links.Descriptor) []string {
	if d.Desc == "" {
		return []string{d.Name}
	}
	return []string{d.Name, d.Desc}
}

// askLinks asks abuse-store about every one of hs alone, at once, for a call
// on id, and answers as askLink would have for the first of hs refused.
func (s *Server) askLinks(ctx context.Context, hs []string, id string, hLog *log.Entry) (string, error) {
	outs, errs := make([]string, len(hs)), make([]error, len(hs))
	var wg sync.WaitGroup
	for i, h := range hs {
		wg.Go(func() { outs[i], errs[i] = s.askLink(ctx, h, nil, id, hLog) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return outs[i], err
		}
	}
	return linkAllowed, nil
}

// askLink asks abuse-store about h and fp (raw; nil asks about h alone) for a
// call on id and answers the outcome: allowed, banned, or error when the
// lookup failed — a link is never served on an unanswered ban check.
func (s *Server) askLink(ctx context.Context, h string, fp []byte, id string, hLog *log.Entry) (string, error) {
	if s.a == nil {
		return linkAllowed, nil
	}
	banned, err := s.a.Link(ctx, h, fp)
	if err != nil {
		hLog.WithError(err).Error("failed to check link abuse")
		return linkError, errors.Wrapf(err, "failed to check abuse id=%s", id)
	}
	if banned {
		hLog.WithField("key", h).Warn("link abused")
		return linkBanned, status.Errorf(codes.PermissionDenied, "restricted by the rightholder id=%s", id)
	}
	return linkAllowed, nil
}
