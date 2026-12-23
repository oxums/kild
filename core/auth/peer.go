package auth

import (
	"errors"
	"net/http"
)

// ErrPeerToken: a token made for the Instances page of another Kild asked for something else.
var ErrPeerToken = errors.New("this access was given to another Kild's Instances page, which may only see this instance's state, alerts and names, and install updates when that was allowed. " +
	"Create a token for anything else: Settings › API tokens, or kild tokens create")

// peerRoutes is everything another Kild's Instances page asks here (core/peers, D377). It is one
// list on purpose: a peer's token reaches nothing else (Authenticate), and its pages may read
// nothing else (core/api/cors.go). So a new route is out of an instance's reach that was taken
// over, until somebody adds it here.
var peerRoutes = map[string]bool{
	"GET /v1/instance":            true,
	"GET /v1/instance/alerts":     true,
	"GET /v1/instance/search":     true,
	"GET /v1/admin/doctor":        true,
	"GET /v1/admin/update":        true,
	"POST /v1/admin/update/check": true,
	"POST /v1/admin/update/apply": true,
	"GET /v1/health":              true,
}

// PeerRoute reports whether another Kild's Instances page may ask this.
func PeerRoute(method, path string) bool { return peerRoutes[method+" "+path] }

// peerMay adds what the other Kild's server does with the token: renew it, and give it back.
func peerMay(r *http.Request, tokenID string) bool {
	return PeerRoute(r.Method, r.URL.Path) ||
		r.Method == http.MethodPost && r.URL.Path == "/v1/me/tokens/"+tokenID+"/rotate" ||
		r.Method == http.MethodDelete && r.URL.Path == "/v1/me/tokens/"+tokenID
}
