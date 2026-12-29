package services

import (
	"context"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/webtor-io/torrent-store/proto"
)

// treeOf is a v2 file tree with one-byte files at the given paths.
func treeOf(paths ...string) map[string]any {
	root := map[string]any{}
	for _, p := range paths {
		dir := root
		for _, name := range strings.Split(p, "/") {
			next, ok := dir[name].(map[string]any)
			if !ok {
				next = map[string]any{}
				dir[name] = next
			}
			dir = next
		}
		dir[""] = map[string]any{"length": 1, "pieces root": strings.Repeat("r", 32)}
	}
	return root
}

// Files lists the v2 tree of a hybrid torrent, so its names are screened, not
// just the ones in files.
func TestStoplistScreensFileTree(t *testing.T) {
	s := mustStoplist(t, noExceptFixture)
	hybrid := func(v1 []string, tree map[string]any) []byte {
		return rawInfoTorrent(t, map[string]any{
			"name": "clean", "files": []any{oneFile(v1, nil)}, "meta version": 2, "file tree": tree,
		})
	}
	for _, tc := range []struct {
		name  string
		raw   []byte
		block bool
	}{
		{"clean", hybrid([]string{"dir", "one"}, treeOf("dir/one")), false},
		{"file name", hybrid([]string{"dir", "one"}, treeOf("dir/one", "dir/foo bar")), true},
		{"folder name", hybrid([]string{"dir", "one"}, treeOf("foo bar/one")), true},
		{"composite across folder and file", hybrid([]string{"dir", "one"}, treeOf("alpha/beta")), true},
		{"composite across two files", hybrid([]string{"dir", "one"}, treeOf("alpha/one", "beta/one")), false},
		{"v2 only", rawInfoTorrent(t, map[string]any{"name": "clean", "meta version": 2, "file tree": treeOf("dir/foo bar")}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, err := s.Check(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			if cr.Found != tc.block {
				t.Errorf("Found = %v, want %v", cr.Found, tc.block)
			}
		})
	}

	// The two lists are the same in an honest hybrid torrent. It isn't
	// screened twice.
	pt, err := parseTorrent(hybrid([]string{"dir", "one"}, treeOf("dir/one", "dir/two")))
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := s.getData(pt); !slices.Equal(data, []string{"clean", "dir one", "dir two"}) {
		t.Errorf("screened %q", data)
	}

	p := newFakeProvider("mem", true)
	srv := NewServer(NewStore([]StoreProvider{p}), nil, s, nil)
	raw := hybrid([]string{"dir", "one"}, treeOf("dir/one", "dir/foo bar"))
	if pt, err = parseTorrent(raw); err != nil {
		t.Fatal(err)
	}
	h := pt.mi.HashInfoBytes().HexString()
	_, _ = p.Push(context.Background(), h, raw)
	if _, err := srv.Files(context.Background(), &pb.FilesRequest{InfoHash: h}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("Files: code = %v, want PermissionDenied", status.Code(err))
	}
}
