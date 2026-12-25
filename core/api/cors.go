package api

// Cross-origin requests for the Instances page of other Kilds (core/peers, D377),
// after MDN's guide to CORS. Narrow on purpose:
//   - Only origins that somebody here allowed, compared whole: they are the ones in
//     this instance's working peer tokens, so revoking the token takes the page's
//     address off the list too. Never "*", never "null".
//   - Only the routes such a token may use (auth.PeerRoute). Everything else
//     answers other origins as before: without CORS headers, so a browser keeps it.
//   - Never Access-Control-Allow-Credentials, and a cookie that comes along is
//     dropped: the token is the only credential from another origin.
// These origins do not join server.http.trusted_origins, which also trusts the cookie.

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
)

var (
	setPeerPages = config.NewDuration("peers.pages.refresh", 30*time.Second, config.GroupOf("Instances"),
		config.Desc("Forget revoked pages after", "Other instances' pages may ask this one while somebody's access for them works. This is how long after a revoked access the page's address still counts; the access itself stops at once."),
		config.UnitOf("ms"), config.Range(1_000, 3_600_000), config.IsAdvanced())
	setPreflightAge = config.NewDuration("peers.preflight.max_age", 10*time.Minute, config.GroupOf("Instances"),
		config.Desc("Browsers remember for", "How long a browser may remember that another instance's page is allowed to ask this one, before it checks again."),
		config.UnitOf("ms"), config.Range(0, 86_400_000), config.IsAdvanced())
)

// peerPages is the list of allowed origins, read again when it is old or a token was made.
type peerPages struct {
	mu      sync.Mutex
	origins map[string]bool
	at      time.Time
}

func (p *peerPages) forget() {
	p.mu.Lock()
	p.at = time.Time{}
	p.mu.Unlock()
}

func (s *Server) peerPage(ctx context.Context, origin string) bool {
	if origin == "" || origin == "null" {
		return false
	}
	p := &s.peerPages
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.at) > setPeerPages.Get(s.cfg, config.Instance) {
		list, err := s.p2.tokens.PeerAccesses(context.WithoutCancel(ctx))
		if err != nil {
			s.log.Warn("reading which instances may ask this one", "err", err)
			return false
		}
		p.origins, p.at = map[string]bool{}, time.Now()
		for _, a := range list {
			p.origins[a.Origin] = true
		}
	}
	return p.origins[origin]
}

func (s *Server) peerCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		method := r.Method
		preflight := method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""
		if preflight {
			method = r.Header.Get("Access-Control-Request-Method")
		}
		if origin == "" || !auth.PeerRoute(method, r.URL.Path) || s.ownOrigin(r, origin) {
			next.ServeHTTP(w, r)
			return
		}
		ok := s.peerPage(r.Context(), origin)
		// An address in server.http.trusted_origins may already use the cookie, and may be a page as well.
		trusted := slices.Contains(s.origins, origin)
		if trusted && !ok {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Add("Vary", "Origin")
		if ok {
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Expose-Headers", "ETag, Retry-After")
		}
		if preflight { // answered here: it never reaches an operation and needs no sign-in
			h.Add("Vary", "Access-Control-Request-Method")
			h.Add("Vary", "Access-Control-Request-Headers")
			if !ok {
				writeProblem(w, http.StatusForbidden, "cross_origin", "Cross-origin request refused",
					"No Instances page of this address may ask this Kild. Sign in to it from that page first.")
				return
			}
			h.Set("Access-Control-Allow-Methods", method)
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, If-Match, Idempotency-Key")
			h.Set("Access-Control-Max-Age", strconv.Itoa(int(setPreflightAge.Get(s.cfg, config.Instance)/time.Second)))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if ok && !trusted {
			r = r.Clone(r.Context())
			r.Header.Del("Cookie")
			if scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " "); strings.EqualFold(scheme, "Bearer") {
				// The check against forged requests is about cookies; this one carries none, only a token no other site has.
				r.Header.Del("Origin")
				r.Header.Del("Sec-Fetch-Site")
			}
		}
		next.ServeHTTP(w, r)
	})
}

// ownOrigin: this instance's own dashboard, which signs in with its cookie.
func (s *Server) ownOrigin(r *http.Request, origin string) bool {
	_, host, _ := strings.Cut(origin, "://")
	return r.Header.Get("Sec-Fetch-Site") == "same-origin" || strings.EqualFold(host, r.Host) || origin == s.publicURL()
}
