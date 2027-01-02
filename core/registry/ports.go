package registry

// What an image says it listens on: EXPOSE in its Dockerfile, ExposedPorts in
// its config (https://github.com/opencontainers/image-spec/blob/main/config.md).
// It is documentation and opens nothing, so Kild only suggests it (D507).

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/distribution/reference"

	"github.com/oxums/kild/core/config"
)

// ImagePorts lists what an image exposes ("8080/tcp", "53/udp", or "8080"),
// read from its registry without pulling it and remembered as Platforms are
// (images.platforms.*). An error means nobody knows.
func (r *Registry) ImagePorts(ctx context.Context, ref string) ([]string, error) {
	if _, err := reference.ParseNormalizedNamed(ref); err != nil { // also a reference with a ${{variable}} in it
		return nil, fmt.Errorf("%q: %w (%w)", ref, errNoReference, err)
	}
	now, key := time.Now(), platformsKey(ctx, ref)
	old, ok := r.ports.get(key)
	known := ok && old.err == nil
	if known && now.Sub(old.at) < setPlatformsTTL.Get(r.cfg, config.Instance) || ok && now.Sub(old.failed) < setPlatformsRetry.Get(r.cfg, config.Instance) {
		return old.ports, old.err
	}
	asked := r.ports.asks.DoChan(key, func() (any, error) {
		// Not ended when the first caller leaves: others may wait for the same answer.
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setPlatformsTimeout.Get(r.cfg, config.Instance))
		defer cancel()
		e := platformsEntry{at: now}
		if e.ports, e.err = r.readPorts(lctx, ref); e.err != nil {
			if known { // old is better than nothing
				e = old
			}
			e.failed = now
		}
		r.ports.put(key, e, setPlatformsKept.Get(r.cfg, config.Instance))
		return e.ports, e.err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case a := <-asked:
		p, _ := a.Val.([]string)
		return p, a.Err
	}
}

func (r *Registry) readPorts(ctx context.Context, ref string) ([]string, error) {
	up, repo, tag, done, err := r.guardedUpstream(ref)
	if err != nil {
		return nil, err
	}
	defer done()
	c, err := r.remoteConfig(ctx, up, repo, tag, true)
	return slices.Sorted(maps.Keys(c.ExposedPorts)), err
}

// BuiltPorts is ImagePorts for an image in Kild's own registry, which holds
// every project's: only for a reference Kild gave to a build of the service
// that is asked about, never for one that somebody typed.
func (r *Registry) BuiltPorts(ref string) ([]string, error) {
	if _, own := Own(r.cfg, ref); !own {
		return nil, fmt.Errorf("%s is not in this server's registry", ref)
	}
	_, repo, tag := SplitImageRef(ref)
	d, err := r.resolve(repo, tagOrDigest(ref, tag))
	if err != nil {
		return nil, err
	}
	var m platformManifest
	if err := r.readBlob(d.Digest, &m); err != nil {
		return nil, err
	}
	if child := m.child(true); child != "" {
		if err := r.readBlob(child, &m); err != nil {
			return nil, err
		}
	}
	if m.Config == nil {
		return nil, nil
	}
	var doc struct {
		Config imageConfig `json:"config"`
	}
	err = r.readBlob(m.Config.Digest, &doc)
	return slices.Sorted(maps.Keys(doc.Config.ExposedPorts)), err
}

// readBlob reads a manifest or a config, which are small: one over registry.manifest.max_size is refused, as a remote one is.
func (r *Registry) readBlob(digest string, v any) error {
	hx, err := parseDigest(digest)
	if err != nil {
		return err
	}
	p := r.blobPath(hx)
	if st, err := os.Stat(p); err != nil {
		return err
	} else if most := int64(setManifestMax.Get(r.cfg, config.Instance)); st.Size() > most {
		return fmt.Errorf("%s has %d bytes, over the limit of %d", digest, st.Size(), most)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}
