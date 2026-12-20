package gate

import (
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

// One transport for every route, so connections to the core are reused.
var coreTransport = &http.Transport{ResponseHeaderTimeout: 15 * time.Second, MaxIdleConns: 8, IdleConnTimeout: time.Minute}

// Forward sends a reserved-path request to the core's reserved-path server
// (Config.Core), telling it which service the route is, the client address
// the gate trusts and the original host and scheme. Headers of these names
// that the client sent are dropped first, so a visitor cannot choose them.
// The core answers 502 when it cannot be reached: the page says so.
func Forward(cfg *Config, clientIP, proto string) http.Handler {
	if cfg == nil || cfg.Core == "" {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Kild: this route has no gate config, so "+r.URL.Path+" does not exist here.", http.StatusNotFound)
		})
	}
	target := &url.URL{Scheme: "http", Host: cfg.Core}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			host := pr.In.Host
			pr.SetURL(target)
			for k := range pr.Out.Header {
				if strings.HasPrefix(strings.ToLower(k), "x-kild-") || strings.EqualFold(k, "X-Forwarded-For") {
					pr.Out.Header.Del(k)
				}
			}
			pr.Out.Header.Set(HeaderToken, cfg.Token)
			pr.Out.Header.Set(HeaderResource, cfg.Resource)
			pr.Out.Header.Set(HeaderProject, cfg.Project)
			pr.Out.Header.Set(HeaderClientIP, clientIP)
			pr.Out.Header.Set(HeaderHost, host)
			pr.Out.Header.Set(HeaderProto, proto)
			pr.Out.Host = host
		},
		FlushInterval: -1,
		Transport:     coreTransport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "Kild: the router could not reach Kild's core to show this page ("+err.Error()+"). Try again in a moment; if it lasts, check that the Kild server is running.\n")
		},
	}
}
