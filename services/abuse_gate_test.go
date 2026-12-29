package services

import (
	"bytes"
	"context"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	pb "github.com/webtor-io/torrent-store/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestAbuseGateMatrix pins the per-RPC blocking matrix documented in
// abuse_gate.go. Every row there is a decision; an RPC dropping out of its
// row must turn this test red rather than wait for an audit to notice.
func TestAbuseGateMatrix(t *testing.T) {
	t.Run("banned infohash", func(t *testing.T) {
		a := &fakeAbuse{byHash: map[string]bool{}, byDigest: map[string]bool{}}
		srv, h, raw := serverWithTorrent(t, a)
		a.byHash[h] = true

		if _, err := srv.Pull(context.Background(), &pb.PullRequest{InfoHash: h}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Pull: code = %v, want PermissionDenied", status.Code(err))
		}
		if _, err := srv.Push(context.Background(), &pb.PushRequest{Torrent: raw}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Push: code = %v, want PermissionDenied", status.Code(err))
		}
		if _, err := srv.Files(context.Background(), &pb.FilesRequest{InfoHash: h}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Files: code = %v, want PermissionDenied", status.Code(err))
		}
		if _, err := srv.Fingerprint(context.Background(), &pb.FingerprintRequest{InfoHash: h}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Fingerprint: code = %v, want PermissionDenied", status.Code(err))
		}
		// Touch of a public hash is ungated by design: it refreshes the
		// storage TTL, and serving is gated at Pull/Files.
		if _, err := srv.Touch(context.Background(), &pb.TouchRequest{InfoHash: h}); err != nil {
			t.Fatalf("Touch must stay ungated, got %v", err)
		}
	})

	// S9: a banned hash is refused before its private record is read.
	t.Run("banned private infohash, Touch with a uid", func(t *testing.T) {
		srv, p, obj := privateServer(t)
		h := seedPrivate(t, srv, p, true)
		srv.a = &fakeAbuse{byHash: map[string]bool{h: true}}
		reads := obj.count("get", "private/")
		_, err := srv.Touch(context.Background(), &pb.TouchRequest{InfoHash: h, Caller: &pb.Caller{Uid: uidA}})
		wantRefusal(t, err, codes.PermissionDenied, "")
		if obj.count("get", "private/") != reads {
			t.Fatal("record of a banned hash was read")
		}
	})

	t.Run("banned payload under another infohash", func(t *testing.T) {
		a := &fakeAbuse{byHash: map[string]bool{}, byDigest: map[string]bool{}}
		srv, h, raw := serverWithTorrent(t, a)
		a.byDigest[digestOf(t, raw)] = true

		if _, err := srv.Files(context.Background(), &pb.FilesRequest{InfoHash: h}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Files: code = %v, want PermissionDenied", status.Code(err))
		}
		if _, err := srv.Pull(context.Background(), &pb.PullRequest{InfoHash: h}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Pull: code = %v, want PermissionDenied", status.Code(err))
		}
		if _, err := srv.Push(context.Background(), &pb.PushRequest{Torrent: raw}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("Push: code = %v, want PermissionDenied", status.Code(err))
		}
		// Fingerprint deliberately still answers: its consumers are the abuse
		// tooling, and the fingerprint of a payload-blocked torrent is exactly
		// what they come to fetch.
		if _, err := srv.Fingerprint(context.Background(), &pb.FingerprintRequest{InfoHash: h}); err != nil {
			t.Fatalf("Fingerprint must serve a payload-blocked torrent, got %v", err)
		}
		if _, err := srv.Touch(context.Background(), &pb.TouchRequest{InfoHash: h}); err != nil {
			t.Fatalf("Touch must stay ungated, got %v", err)
		}
	})

	t.Run("banned link id", func(t *testing.T) {
		srv, _, _, a := linkServer(t)
		id, raw, _ := direct(t, srcA, etag1, fpF)
		mustPushLink(t, srv, raw)
		a.byHash[id] = true

		_, err := srv.PushLink(ctx, &pb.PushLinkRequest{Descriptor_: raw})
		wantRefusal(t, err, codes.PermissionDenied, "")
		_, err = srv.PullLink(ctx, &pb.PullLinkRequest{Id: id})
		wantRefusal(t, err, codes.PermissionDenied, "")
		_, err = srv.Files(ctx, &pb.FilesRequest{InfoHash: id})
		wantRefusal(t, err, codes.PermissionDenied, "")
		// Touch refreshes the storage TTL; serving is gated by the reads.
		_, err = srv.Touch(ctx, &pb.TouchRequest{InfoHash: id})
		wantRefusal(t, err, codes.OK, "")
		// A link id is no torrent: refused before any gate.
		_, err = srv.Pull(ctx, &pb.PullRequest{InfoHash: id})
		wantRefusal(t, err, codes.PermissionDenied, reasonLinkClass)
		_, err = srv.Fingerprint(ctx, &pb.FingerprintRequest{InfoHash: id})
		wantRefusal(t, err, codes.PermissionDenied, reasonLinkClass)
	})
}

// A torrent the stoplist refused at Push is never stored, so Touch used to
// answer NotFound and the caller resolved the same magnet again, only to be
// refused again. Touch now refuses it too — but only under the rules that
// refused it.
func TestTouchRemembersStoplistRefusal(t *testing.T) {
	srv := NewServer(NewStore([]StoreProvider{newFakeProvider("mem", true)}), nil, mustStoplist(t, noExceptFixture), nil)
	raw := makeRawTorrent(t, metainfo.Info{Name: "foo bar", Length: 1500, PieceLength: 1024, Pieces: make([]byte, 2*20)})
	pt, err := parseTorrent(raw)
	if err != nil {
		t.Fatal(err)
	}
	h := pt.mi.HashInfoBytes().HexString()
	touch := func() codes.Code {
		_, err := srv.Touch(context.Background(), &pb.TouchRequest{InfoHash: h})
		return status.Code(err)
	}

	if c := touch(); c != codes.NotFound {
		t.Fatalf("Touch before any Push: code = %v, want NotFound", c)
	}
	if _, err := srv.Push(context.Background(), &pb.PushRequest{Torrent: raw}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Push: code = %v, want PermissionDenied", status.Code(err))
	}
	if c := touch(); c != codes.PermissionDenied {
		t.Fatalf("Touch after the refusal: code = %v, want PermissionDenied", c)
	}
	// Different rules, different version: the refusal no longer stands.
	srv.sl = mustStoplist(t, exceptFixture)
	if c := touch(); c != codes.NotFound {
		t.Fatalf("Touch under another stoplist version: code = %v, want NotFound", c)
	}
}

// The comment and createdBy are not part of the infohash: a file refused only
// by its comment says nothing about the magnet's payload (magnet2torrent sends
// its own constant pair), so Touch must not start refusing the infohash.
func TestTouchIgnoresRefusalByComment(t *testing.T) {
	srv := NewServer(NewStore([]StoreProvider{newFakeProvider("mem", true)}), nil, mustStoplist(t, noExceptFixture), nil)
	infoBytes, err := bencode.Marshal(metainfo.Info{Name: "clean name", Length: 1500, PieceLength: 1024, Pieces: make([]byte, 2*20)})
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes, Comment: "foo bar"}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Push(context.Background(), &pb.PushRequest{Torrent: buf.Bytes()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Push: code = %v, want PermissionDenied", status.Code(err))
	}
	_, err = srv.Touch(context.Background(), &pb.TouchRequest{InfoHash: mi.HashInfoBytes().HexString()})
	if c := status.Code(err); c != codes.NotFound {
		t.Fatalf("Touch after a refusal by comment: code = %v, want NotFound", c)
	}
}
