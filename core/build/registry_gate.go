package build

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"sync/atomic"
)

// registryGate is all a build in a microVM sees of Kild's registry: an
// allow-list in front of it (D359). The registry itself has one login for
// everything, or none, so whoever reaches it can read and replace every
// project's images. Repositories are named without a host: "kild/prj_1/svc_1".
type registryGate struct {
	// Registry answers what the gate lets through, with the login it wants. nil: it is off.
	Registry func() (h http.Handler, user, password string)
	Write    []string // these repositories, and reading them
	Read     []string // these repositories
	Under    []string // every repository below these paths: "mirror", "kild/prj_1"
	Max      int64    // bytes the build may send in all, 0: no limit

	sent atomic.Int64
	full atomic.Bool // it wanted to send more than Max
}

// writeCost is what a write counts at least: each leaves a file, and files run out too.
const writeCost = 64 << 10

// spend counts n more bytes, and is false when they are too many.
func (g *registryGate) spend(n int64) bool {
	if g.Max == 0 || g.sent.Add(n) <= g.Max {
		return true
	}
	g.full.Store(true)
	return false
}

// spending counts a body whose length nobody announced.
type spending struct {
	io.ReadCloser
	g *registryGate
}

func (s spending) Read(p []byte) (int, error) {
	n, err := s.ReadCloser.Read(p)
	if !s.g.spend(int64(n)) {
		return 0, errors.New(tooMuch)
	}
	return n, err
}

const tooMuch = "the build sent more than builder.microvm.max_upload allows. Make its image or its build cache smaller, or raise that setting"

// gateRoute is what may follow a repository's name. Everything else, such as
// _catalog, is refused.
var gateRoute = regexp.MustCompile(`^(.+)/(manifests/[^/]+|blobs/sha256:[a-f0-9]{64}|blobs/uploads/|blobs/uploads/[^/]+|tags/list|referrers/[^/]+)$`)

// gateHeaders are the request headers the registry gets. The rest stays here:
// a login of the VM's own, hop-by-hop headers, X-Forwarded-*.
var gateHeaders = []string{"Accept", "Content-Type", "Content-Range", "Range", "If-None-Match", "User-Agent"}

func (g *registryGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if why := g.refuse(r); why != "" {
		gateError(w, http.StatusForbidden, "DENIED", why)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if !g.spend(max(r.ContentLength, writeCost)) {
			gateError(w, http.StatusRequestEntityTooLarge, "DENIED", tooMuch)
			return
		}
		if r.ContentLength < 0 {
			r.Body = spending{r.Body, g}
		}
	}
	h, user, password := g.Registry()
	if h == nil {
		gateError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "Kild's registry is not running. Turn it on (registry.enabled), restart kild and deploy again")
		return
	}
	// A request of our own, from what was checked: what net/http made of the
	// other one (its Host, an absolute address, more headers) goes no further.
	out, err := http.NewRequestWithContext(r.Context(), r.Method, "http://registry"+r.URL.Path, r.Body)
	if err != nil {
		gateError(w, http.StatusBadRequest, "UNSUPPORTED", "the request cannot be read: "+err.Error())
		return
	}
	out.ContentLength, out.RemoteAddr = r.ContentLength, "microvm-build"
	q := r.URL.Query()
	// "take this blob from that repository": BuildKit uploads it when the registry does not.
	q.Del("mount")
	q.Del("from")
	out.URL.RawQuery = q.Encode()
	for _, k := range gateHeaders {
		if v := r.Header.Values(k); len(v) > 0 {
			out.Header[k] = v
		}
	}
	if user != "" {
		out.SetBasicAuth(user, password)
	}
	h.ServeHTTP(w, out)
}

// refuse says why a request goes no further, "" when it may.
func (g *registryGate) refuse(r *http.Request) string {
	p := r.URL.Path
	const only = "a build in a microVM only reaches its own images, its build cache and the pull-through cache of base images in Kild's registry"
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if p == "/v2/" || p == "/v2" {
		if read {
			return ""
		}
		return r.Method + " " + p + " is refused: " + only
	}
	// No client needs an escape in these paths, and every one is a way to say
	// one path here and another one there.
	if strings.Contains(r.URL.EscapedPath(), "%") || strings.TrimSuffix(p, "/") != path.Clean(p) {
		return fmt.Sprintf("the path %q is refused: write it without escapes, empty elements and dots", p)
	}
	rest, ok := strings.CutPrefix(p, "/v2/")
	m := gateRoute.FindStringSubmatch(rest)
	if !ok || m == nil {
		return fmt.Sprintf("%s %s is refused: %s", r.Method, p, only)
	}
	repo, what := m[1], m[2]
	upload := strings.HasPrefix(what, "blobs/uploads/")
	write := r.Method == http.MethodPost && what == "blobs/uploads/" ||
		(r.Method == http.MethodPut || r.Method == http.MethodPatch) && upload && what != "blobs/uploads/" ||
		r.Method == http.MethodPut && strings.HasPrefix(what, "manifests/")
	for _, own := range g.Write {
		if repo == own && (read || write) {
			return ""
		}
	}
	if read && !upload {
		for _, other := range g.Read {
			if repo == other {
				return ""
			}
		}
		for _, dir := range g.Under {
			if strings.HasPrefix(repo, dir+"/") {
				return ""
			}
		}
	}
	return fmt.Sprintf("%s on the repository %s is refused: %s", r.Method, repo, only)
}

// gateError answers in the registry API's own format: BuildKit prints the message.
func gateError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": code, "message": message}}}) // the client is gone: nothing to do
}
