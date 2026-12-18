package router

// Headers between an exposure's origin front and the router (D140,
// plugins/ingress/internal/front). The front sets both on every request it
// forwards, replacing what the visitor sent.
const (
	// ExposureHeader carries the exposure's token: the kild-exposure-only
	// rule refuses an exposure route without its own exposure's token, and
	// Kild's tunnel door trusts nothing else. Removed before the request
	// reaches a service.
	ExposureHeader = "X-Kild-Exposure"
	// ClientIPHeader is the visitor's address as the exposure's own connector
	// reported it (Cloudflare's CF-Connecting-IP, tailscaled's X-Forwarded-For).
	ClientIPHeader = "X-Kild-Client-Ip"
)
