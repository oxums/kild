package kvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// The systems a machine can be made from: the index of a simplestreams server,
// which is what Incus itself reads when it is told an alias. Only this list is
// read here; the image is downloaded and checked by Incus.

// indexPath and maxIndex: images.linuxcontainers.org's index is about 1.5 MB.
const (
	indexPath = "/streams/v1/images.json"
	maxIndex  = 64 << 20
)

type image struct {
	*containerv1.VmImage
	names        []string // all its aliases
	noSecureBoot bool     // its boot loader is not signed
	agentDrive   bool     // its kernel has no 9p, so the guest agent comes on a CD
}

type imageList struct {
	mu     sync.Mutex
	remote string
	at     time.Time
	list   []image
	http   http.Client // tests replace its transport
}

// get answers the systems for a processor. When the server does not answer,
// the last list is as good: what is on it can still be made, or says why not.
func (l *imageList) get(ctx context.Context, c *Config, arch string) ([]image, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.remote == c.ImageRemote && time.Since(l.at) < mins(c.ImageListMinutes) {
		return l.list, nil
	}
	ctx, cancel := context.WithTimeout(ctx, secs(c.RequestTimeout))
	defer cancel()
	list, err := l.fetch(ctx, strings.TrimSuffix(c.ImageRemote, "/")+indexPath, arch)
	if err != nil {
		if l.remote == c.ImageRemote && len(l.list) > 0 {
			return l.list, nil
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("the image server %s did not send its list of systems (%w). Is this server online, and does its firewall let it out? Another image server can be set in %s", c.ImageRemote, err, settingsAt))
	}
	l.remote, l.at, l.list = c.ImageRemote, time.Now(), list
	return list, nil
}

func (l *imageList) fetch(ctx context.Context, address, arch string) ([]image, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	res, err := l.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("it answered %s", res.Status)
	}
	list, err := parseIndex(io.LimitReader(res.Body, maxIndex), arch)
	if err == nil && len(list) == 0 {
		err = errors.New("it has no virtual machines for " + arch)
	}
	return list, err
}

func parseIndex(r io.Reader, arch string) ([]image, error) {
	var doc struct {
		Products map[string]struct {
			Aliases      string         `json:"aliases"`
			Arch         string         `json:"arch"`
			OS           string         `json:"os"`
			Release      string         `json:"release"`
			Variant      string         `json:"variant"`
			Requirements map[string]any `json:"requirements"`
			Versions     map[string]struct {
				Items map[string]struct {
					Type string `json:"ftype"`
					Size uint64 `json:"size"`
				} `json:"items"`
			} `json:"versions"`
		} `json:"products"`
	}
	if err := json.NewDecoder(r).Decode(&doc); err != nil {
		return nil, fmt.Errorf("its list cannot be read: %w", err)
	}
	var out []image
	for _, p := range doc.Products {
		if p.Arch != arch || len(p.Versions) == 0 {
			continue
		}
		var size uint64
		for _, it := range p.Versions[slices.Max(slices.Collect(maps.Keys(p.Versions)))].Items {
			if it.Type == "disk-kvm.img" {
				size = it.Size
			}
		}
		var names []string
		for a := range strings.SplitSeq(p.Aliases, ",") {
			if a = strings.TrimSpace(a); aliasPattern.MatchString(a) {
				names = append(names, a)
			}
		}
		if size == 0 || len(names) == 0 {
			continue
		}
		is := func(key, v string) bool { return strings.EqualFold(fmt.Sprint(p.Requirements[key]), v) }
		out = append(out, image{names: names, noSecureBoot: is("secureboot", "false"), agentDrive: is("cdrom_agent", "true"),
			VmImage: &containerv1.VmImage{Alias: pick(names), Os: p.OS, Release: p.Release, Variant: p.Variant, CloudInit: p.Variant == "cloud", SizeBytes: size}})
	}
	slices.SortFunc(out, func(a, b image) int { return strings.Compare(a.Alias, b.Alias) })
	return out, nil
}

// pick takes the name people know: debian/13/cloud rather than debian/trixie/cloud,
// and debian/13 rather than debian/13/default.
func pick(names []string) string {
	return slices.MinFunc(names, func(a, b string) int {
		rank := func(s string) int {
			n := 2 * strings.Count(s, "/")
			if !strings.ContainsAny(s, "0123456789") {
				n++
			}
			return n
		}
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
}

// find is the system of a name; nil: the list has none.
func find(list []image, alias string) *image {
	for i := range list {
		if slices.Contains(list[i].names, alias) {
			return &list[i]
		}
	}
	return nil
}

func (b *backend) ListVmImages(ctx context.Context, _ *connect.Request[containerv1.ListVmImagesRequest]) (*connect.Response[containerv1.ListVmImagesResponse], error) {
	if _, err := b.conn(); err != nil {
		return nil, err
	}
	list, err := b.images.get(ctx, b.cfg.Get(), b.arch)
	if err != nil {
		return nil, err
	}
	res := &containerv1.ListVmImagesResponse{}
	for _, i := range list {
		res.Images = append(res.Images, i.VmImage)
	}
	return connect.NewResponse(res), nil
}
