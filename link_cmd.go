package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"time"

	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
	"github.com/webtor-io/torrent-store/links"
	s "github.com/webtor-io/torrent-store/services"
	p "github.com/webtor-io/torrent-store/services/providers"
)

// makeLinkCMD builds the operator's view of link records: info reads one
// descriptor, keys lists the versions of an address, rm deletes a record. It
// reads S3 past every gate (a banned link has to be visible to the one who
// decides on it) and never prints the source address: only its host and site.
func makeLinkCMD() cli.Command {
	sub := func(name, usage string, action cli.ActionFunc, flags ...cli.Flag) cli.Command {
		c := cli.Command{Name: name, Usage: usage, Action: action, Flags: flags}
		c.Flags = cs.RegisterS3ClientFlags(c.Flags)
		c.Flags = cs.RegisterRedisClientFlags(c.Flags)
		c.Flags = p.RegisterRedisFlags(c.Flags)
		c.Flags = p.RegisterS3Flags(c.Flags)
		return c
	}
	id := cli.StringFlag{Name: "id", Usage: "link ID"}
	return cli.Command{
		Name:  "link",
		Usage: "inspects and removes link records",
		Subcommands: []cli.Command{
			sub("info", "prints one link record as JSON, without its address", linkAction(func(ctx context.Context, l *linkTool, c *cli.Context) error {
				return l.info(ctx, c.String("id"))
			}), id),
			sub("keys", "lists the link IDs of an address (--url) or of a source key (--sk)", linkAction(func(ctx context.Context, l *linkTool, c *cli.Context) error {
				return l.keys(ctx, c.String("url"), c.String("sk"))
			}), cli.StringFlag{Name: "url", Usage: "source address"}, cli.StringFlag{Name: "sk", Usage: "source key, 40 hex"}),
			sub("rm", "deletes link/<ID> from S3 and Redis", linkAction(func(ctx context.Context, l *linkTool, c *cli.Context) error {
				return l.rm(ctx, c.String("id"))
			}), id),
		},
	}
}

func linkAction(run func(context.Context, *linkTool, *cli.Context) error) cli.ActionFunc {
	return func(c *cli.Context) error {
		// Badger is deliberately absent — see sharedProviders.
		shared, closeShared := sharedProviders(c, &http.Client{Timeout: time.Minute})
		defer closeShared()
		l, err := newLinkTool(shared, os.Stdout)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		return run(ctx, l, c)
	}
}

// linkCache is the part of *p.Redis the tool needs.
type linkCache interface {
	Delete(ctx context.Context, key string) error
}

type linkTool struct {
	obj   s.RecordObjects
	redis linkCache // nil without Redis
	out   io.Writer
}

// newLinkTool takes S3 and Redis out of the shared providers. redis stays a
// true nil interface without Redis: p.NewRedis answers a nil *p.Redis, and
// assigning that would pass a nil check and panic in rm after S3 was cleared.
func newLinkTool(shared []s.StoreProvider, out io.Writer) (*linkTool, error) {
	obj := rawS3(shared)
	if obj == nil {
		return nil, errors.New("USE_S3 is not set: link records live in S3")
	}
	return linkToolOf(obj, shared, out), nil
}

func linkToolOf(obj s.RecordObjects, shared []s.StoreProvider, out io.Writer) *linkTool {
	l := &linkTool{obj: obj, out: out}
	for _, sp := range shared {
		if r, ok := sp.(*p.Redis); ok && r != nil {
			l.redis = r
		}
	}
	return l
}

var errNotLinkID = errors.New("not a link id")

func (l *linkTool) print(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(l.out, string(b))
	return err
}

func (l *linkTool) info(ctx context.Context, id string) error {
	if !links.Is(id) {
		return errNotLinkID
	}
	b, err := l.obj.GetObject(ctx, s.LinkKey(id))
	if err != nil {
		return fmt.Errorf("link %s: %w", id, err)
	}
	d, err := links.Parse(b)
	if err != nil {
		return fmt.Errorf("link %s: %w", id, err)
	}
	verify := "ok"
	if err := links.Verify(id, d); err != nil {
		verify = err.Error()
	}
	m := map[string]any{
		"id": id, "kind": d.K, "sk": d.SK, "host": d.Host(), "site": links.Site(d.Host()),
		"size": d.Size, "type": d.Type, "name": d.Name, "etag": d.ETag, "mtime": d.MTime,
		"strong": links.Strong(d.ETag), "secure": d.Secure(),
		// fp is for the operator's session; fph is what automated bans key on.
		"fp": d.FP, "fph": d.HostFP(), "verify": verify,
	}
	// A clip's key and page are its address and stay out, as src does.
	if d.K == links.KindClip {
		m["plat"], m["fmt"] = d.Plat, d.Fmt
	}
	return l.print(m)
}

var skRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (l *linkTool) keys(ctx context.Context, rawURL, sk string) error {
	if (rawURL == "") == (sk == "") {
		return errors.New("give exactly one of --url and --sk")
	}
	if rawURL != "" {
		norm, err := links.Normalize(rawURL)
		switch {
		case errors.Is(err, links.ErrSigned):
			return errors.New("address refused: it carries a signature or credentials, no link can exist for it")
		case err != nil:
			return errors.New("address refused: not a usable address")
		}
		sk = links.SourceKey(norm)
	} else if !skRe.MatchString(sk) {
		return errors.New("--sk must be 40 lower-case hex")
	}
	ids, err := s.LinkVersions(ctx, l.obj, sk)
	if err != nil {
		return fmt.Errorf("listing versions: %w", err)
	}
	if ids == nil {
		ids = []string{}
	}
	return l.print(map[string]any{"sk": sk, "ids": ids})
}

func (l *linkTool) rm(ctx context.Context, id string) error {
	if !links.Is(id) {
		return errNotLinkID
	}
	// Looked up first, so a mistyped id is reported absent, not deleted.
	// Redis is cleared either way: a copy may outlive its S3 record.
	store := "deleted"
	if _, err := l.obj.GetObject(ctx, s.LinkKey(id)); errors.Is(err, s.ErrNotFound) {
		store = "absent"
	} else if err != nil {
		return fmt.Errorf("link %s: s3: %w", id, err)
	} else if err = l.obj.DeleteObject(ctx, s.LinkKey(id)); err != nil {
		return fmt.Errorf("link %s: s3: %w", id, err)
	}
	cache := "off"
	if l.redis != nil {
		if err := l.redis.Delete(ctx, s.LinkKey(id)); err != nil {
			return fmt.Errorf("link %s: s3 %s, redis: %w", id, store, err)
		}
		cache = "deleted"
	}
	fmt.Fprintln(os.Stderr, "badger copies on the pods expire 1h after their last Touch")
	return l.print(map[string]string{"id": id, "s3": store, "redis": cache})
}
