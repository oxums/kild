package api

import (
	"context"
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/deploy"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Exposures (D88): n/cf and n/ts publish services with no public port. A
// service adds a domain of kind "tunnel" naming one; this lists them for that
// picker and for the router screens, with what each publishes right now.

// ExposureRouteView is one route an exposure publishes.
type ExposureRouteView struct {
	RouteID    string   `json:"routeId"`
	ResourceID string   `json:"resourceId,omitempty"`
	Kild       bool     `json:"kild,omitempty" doc:"Kild's own dashboard and API served through this exposure (PUT /v1/publishing/kild), not a service."`
	State      string   `json:"state" enum:"pending,ready,error,unknown"`
	PublicURLs []string `json:"publicUrls"`
	Message    string   `json:"message,omitempty" doc:"What is missing and how to fix it."`
}

// ExposureView is one exposure instance.
type ExposureView struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	Component    string              `json:"component" doc:"n/cf or n/ts."`
	Enabled      bool                `json:"enabled"`
	IsDefault    bool                `json:"isDefault"`
	HostSuffixes []string            `json:"hostSuffixes" doc:"Hosts it can publish end in one of these (n/cf: the zone; n/ts: the tailnet's MagicDNS name). Empty: any, or not known yet."`
	Routes       []ExposureRouteView `json:"routes"`
	Unreachable  string              `json:"unreachable,omitempty" doc:"Why it could not be asked (stopped, crashed, still starting)."`
	// D126: what it reports about itself.
	Wildcard    string           `json:"wildcard,omitempty" doc:"n/cf: the wildcard generated names go under (*.apps.example.com)."`
	Certificate string           `json:"certificate,omitempty" enum:"ok,missing,unknown,override," doc:"n/cf: Cloudflare's edge certificate for the wildcard."`
	Bases       []string         `json:"bases" doc:"Bases it makes generated names under, one label below each."`
	DNSFree     bool             `json:"dnsFree,omitempty" doc:"n/cf in DNS-free mode (D137): it publishes only names one label under its wildcard, and never touches DNS."`
	Problems    []PublishProblem `json:"problems" doc:"What is wrong or worth knowing, with the fix."`
}

var routeStates = map[ingressv1.RouteState]string{ingressv1.RouteState_ROUTE_STATE_PENDING: "pending", ingressv1.RouteState_ROUTE_STATE_READY: "ready", ingressv1.RouteState_ROUTE_STATE_ERROR: "error"}

func (s *Server) exposureViews(ctx context.Context) ([]ExposureView, error) {
	insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
	if err != nil {
		return nil, err
	}
	out := []ExposureView{}
	for _, ci := range insts {
		if !deploy.IsExposure(ci) {
			continue
		}
		v := ExposureView{ID: ci.ID, Name: ci.Name, Component: ci.Component, Enabled: ci.Enabled, IsDefault: ci.IsDefault, HostSuffixes: []string{}, Routes: []ExposureRouteView{},
			Bases: []string{}, Problems: []PublishProblem{}, DNSFree: deploy.PublishKind(ci) == "cf" && deploy.CFDNSFree(ci)}
		if ci.Enabled {
			s.fillExposure(ctx, &v)
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) fillExposure(ctx context.Context, v *ExposureView) {
	c, err := s.deploy.Components().Ingress(v.ID)
	if err != nil {
		v.Unreachable = err.Error()
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	caps, err := c.GetCapabilities(cctx, connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
	if err != nil {
		v.Unreachable = "it did not answer (" + err.Error() + "); open it in Settings → Components for its state and logs"
		return
	}
	v.HostSuffixes = append(v.HostSuffixes, caps.Msg.GetCapabilities().GetHostSuffixes()...)
	st, err := c.GetStatus(cctx, connect.NewRequest(&ingressv1.GetStatusRequest{}))
	if err != nil {
		return
	}
	if x := st.Msg.Exposure; x != nil {
		v.Wildcard, v.Certificate, v.Problems = x.Wildcard, x.Certificate, problemsOf(x.Problems)
		v.Bases = append(v.Bases, x.GeneratedBases...)
	}
	for _, r := range st.Msg.Statuses {
		state := routeStates[r.State]
		if state == "" {
			state = "unknown"
		}
		rv := ExposureRouteView{RouteID: r.RouteId, State: state, PublicURLs: r.PublicUrls, Message: r.Message}
		if rv.PublicURLs == nil {
			rv.PublicURLs = []string{}
		}
		if r.RouteId == deploy.SelfRouteID(v.ID) {
			rv.Kild = true // Kild's own dashboard, not a service (D138)
		} else if i := strings.IndexByte(r.RouteId, ':'); i > 0 {
			rv.ResourceID = r.RouteId[:i]
		}
		v.Routes = append(v.Routes, rv)
	}
}

func (s *Server) registerIngress() {
	s.registerPublishKild() // Kild itself through an exposure (ops_publish_kild.go, D138)
	tags := []string{"Router"}
	type listOut struct {
		Body struct {
			Items []ExposureView `json:"items"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-exposures", Method: http.MethodGet, Path: "/v1/ingress/exposures", Tags: tags,
		Summary: "Cloudflare Tunnel and Tailscale exposures",
		Description: "Every exposure instance (n/cf, n/ts) with the host suffixes it can publish and the routes it publishes now. " +
			"A service publishes a host through one with a domain {\"kind\":\"tunnel\",\"exposure\":\"<id>\",\"host\":\"app.example.com\"}: no port opens on this host."},
		func(ctx context.Context, _ *struct{}) (*listOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			items, err := s.exposureViews(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &listOut{}
			out.Body.Items = items
			return out, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "get-local-ca", Method: http.MethodGet, Path: "/v1/ingress/local-ca", Tags: tags,
		Summary: "The router's local CA",
		Description: "Whether the router has a local CA (n/caddy: hosts under its internal suffixes, such as *.localhost, get certificates from it), " +
			"which hosts it covers, which are also served over plain HTTP, and the root's SHA-256 fingerprint. " +
			"Browsers warn about those certificates until the root (get-local-ca-certificate) is trusted on the machine."},
		func(ctx context.Context, _ *struct{}) (*localCAOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			v, _ := s.localCA(ctx)
			return &localCAOut{Body: v}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "get-local-ca-certificate", Method: http.MethodGet, Path: "/v1/ingress/local-ca.crt", Tags: tags, Security: public,
		Summary: "Download the local CA's root certificate",
		Description: "The root certificate (PEM) of the router's local CA, to install in a trust store: " +
			"`certutil -user -addstore Root kild-local-ca.crt` (Windows), `sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain kild-local-ca.crt` (macOS), " +
			"`sudo cp kild-local-ca.crt /usr/local/share/ca-certificates/ && sudo update-ca-certificates` (Debian, Ubuntu), `sudo trust anchor kild-local-ca.crt` (Fedora). " +
			"No sign-in: a CA certificate is public (its key never leaves the router). 404 when the router has no local CA."},
		func(ctx context.Context, _ *struct{}) (*fileOut, error) {
			v, pem := s.localCA(ctx)
			if pem == "" {
				return nil, problem(http.StatusNotFound, "no_local_ca", "No local CA", v.Message)
			}
			return &fileOut{ContentType: "application/x-pem-file", ContentDisposition: `attachment; filename="kild-local-ca.crt"`, CacheControl: "no-cache", Body: []byte(pem)}, nil
		})
}

// LocalCA is what the dashboard needs to offer a router's local CA: the
// trust hint on local-CA domains (D125).
type LocalCA struct {
	Available         bool     `json:"available" doc:"A router has a local CA to download."`
	CertificateURL    string   `json:"certificateUrl" doc:"Where its root certificate downloads, without sign-in."`
	InternalSuffixes  []string `json:"internalSuffixes" doc:"Hosts ending in these get certificates from the local CA."`
	AllInternal       bool     `json:"allInternal" doc:"Every host gets its certificate from the local CA (n/caddy publicIssuer: internal)."`
	PlainHTTPSuffixes []string `json:"plainHttpSuffixes" doc:"Hosts ending in these are also served over plain HTTP, with no redirect."`
	SHA256            string   `json:"sha256,omitempty" doc:"The root's SHA-256 fingerprint (AB:CD:…), to check what you install."`
	RouterID          string   `json:"routerId,omitempty"`
	Message           string   `json:"message,omitempty" doc:"When there is none: why, and what to do."`
}

type localCAOut struct{ Body LocalCA }

// localCA asks the routers (the default first) for a local CA; the first
// that has one answers, with its PEM.
func (s *Server) localCA(ctx context.Context) (LocalCA, string) {
	v := LocalCA{CertificateURL: "/v1/ingress/local-ca.crt", InternalSuffixes: []string{}, PlainHTTPSuffixes: []string{},
		Message: "No router has a local CA: none is running, or the router (such as n/nginx, n/traefik or n/envoy) makes self-signed certificates instead. " +
			"n/caddy, the built-in router, has one; check Settings → Components."}
	insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
	if err != nil {
		return v, ""
	}
	sort.SliceStable(insts, func(i, j int) bool { return insts[i].IsDefault && !insts[j].IsDefault })
	for _, ci := range insts {
		if !ci.Enabled || deploy.IsExposure(ci) {
			continue
		}
		c, err := s.deploy.Components().Ingress(ci.ID)
		if err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		st, err := c.GetStatus(cctx, connect.NewRequest(&ingressv1.GetStatusRequest{}))
		cancel()
		if err != nil || st.Msg.LocalCaPem == "" {
			continue
		}
		v.Available, v.RouterID, v.Message, v.AllInternal = true, ci.ID, "", st.Msg.AllInternal
		v.InternalSuffixes = append(v.InternalSuffixes, st.Msg.InternalSuffixes...)
		v.PlainHTTPSuffixes = append(v.PlainHTTPSuffixes, st.Msg.PlainHttpSuffixes...)
		if b, _ := pem.Decode([]byte(st.Msg.LocalCaPem)); b != nil {
			sum := sha256.Sum256(b.Bytes)
			v.SHA256 = strings.ToUpper(strings.ReplaceAll(fmt.Sprintf("% x", sum[:]), " ", ":"))
		}
		return v, st.Msg.LocalCaPem
	}
	return v, ""
}
