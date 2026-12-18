package api

// Kild through a tunnel (D138, core/deploy/self.go): Kild's own dashboard and
// API served at a name through an exposure (n/cf, n/ts), besides the address
// it listens on. net.publish.kild.hosts holds the names; these operations
// read, check and set them.
//
// The tunnel door. The router sends those names to a second listener on
// loopback that only routers are told about (as the function gateway,
// core/functions/gateway.go). It answers a request only when it carries one
// of Kild's names as Host and the token of that name's exposure
// (X-Kild-Exposure, D140), which only the exposure's origin front sends
// (plugins/ingress/internal/front): the proof it came through that tunnel and
// no other, whatever net.publish.exposure_only says. Only there:
//   - the request counts as HTTPS (the tunnel ends TLS): session cookies get
//     Secure and the __Host- prefix, SSO callbacks are https;
//   - the visitor's address is the one the front read from its own
//     connector (X-Kild-Client-Ip: Cloudflare's CF-Connecting-IP for n/cf,
//     tailscaled's X-Forwarded-For for n/ts). The main listener never reads
//     it, so a client that reaches the server directly can't forge its
//     address past the sign-in rate limit.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router"
)

const evPublishingKild = "publishing.kild"

// publicURLKey is cmd/kild's setting; absent in API-only builds and unit tests.
const publicURLKey = "server.public_url"

// selfDoor is the tunnel door: the listener and what it knows of Kild's names.
type selfDoor struct {
	mu   sync.Mutex
	bind string
	ln   net.Listener
	srv  *http.Server
	raw  string            // net.publish.kild.hosts the vias were read for
	vias map[string]string // one of Kild's names → its exposure ("" when the exposure is gone)
}

// settingDuration reads a duration setting another package registers, def when it is absent (unit tests).
func (s *Server) settingDuration(key string, def time.Duration) time.Duration {
	if _, ok := config.Lookup(key); !ok {
		return def
	}
	if ms, ok := s.cfg.Resolve(key, config.Instance).Value.(float64); ok {
		return time.Duration(ms) * time.Millisecond
	}
	return def
}

// selfEndpoint is the door's address, opening it first if need be; it moves
// when net.publish.kild.bind changes (the next route sync sends the new address).
func (s *Server) selfEndpoint() (string, error) {
	bind := strings.TrimSpace(deploy.SetSelfBind.Get(s.cfg, config.Instance))
	if bind == "" {
		bind = "127.0.0.1"
	}
	d := &s.door
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ln != nil && d.bind == bind {
		return d.ln.Addr().String(), nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bind, "0"))
	if err != nil {
		if d.ln != nil {
			s.log.Warn("tunnel door: can't move to the new address, staying on the old one; fix net.publish.kild.bind", "bind", bind, "err", err)
			return d.ln.Addr().String(), nil
		}
		return "", fmt.Errorf("the tunnel door can't listen on %s (%v), so the router has nowhere to send Kild's own names. "+
			"Set it to an address of this machine: kild config set net.publish.kild.bind 127.0.0.1", bind, err)
	}
	if d.srv != nil {
		go closeDoor(d.srv)
	}
	srv := &http.Server{Handler: s.doorHandler(s.Handler()),
		ReadHeaderTimeout: s.settingDuration("server.http.read_header_timeout", 10*time.Second),
		IdleTimeout:       s.settingDuration("server.http.idle_timeout", 2*time.Minute)}
	d.bind, d.ln, d.srv = bind, ln, srv
	go func() { _ = srv.Serve(ln) }() // ends with ErrServerClosed at shutdown
	s.log.Debug("tunnel door listening", "addr", ln.Addr().String())
	return ln.Addr().String(), nil
}

func closeDoor(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx) // live sockets are told goodbye by the hub first
}

// stopDoor closes the tunnel door at shutdown.
func (s *Server) stopDoor() {
	s.door.mu.Lock()
	srv := s.door.srv
	s.door.srv, s.door.ln = nil, nil
	s.door.mu.Unlock()
	if srv != nil {
		closeDoor(srv)
	}
}

// doorVia is the exposure that publishes host as Kild's name, and whether
// host is one of Kild's names through an exposure that still exists.
func (s *Server) doorVia(ctx context.Context, host string) (string, bool) {
	raw := deploy.SetSelfHosts.Get(s.cfg, config.Instance)
	d := &s.door
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.vias == nil || d.raw != raw {
		insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
		if err != nil {
			s.log.Warn("tunnel door: list exposures", "err", err)
			return "", false
		}
		byID := map[string]*domain.ComponentInstance{}
		for _, ci := range insts {
			byID[ci.ID] = ci
		}
		vias := map[string]string{}
		for _, h := range deploy.ParseSelfHosts(raw) {
			if deploy.IsExposure(byID[h.Via]) {
				vias[h.Host] = h.Via
			}
		}
		d.raw, d.vias = raw, vias
	}
	v, ok := d.vias[host]
	return v, ok
}

// doorHandler serves the dashboard and API to requests the router sent to
// the tunnel door: only Kild's own names, only through their own exposure,
// as HTTPS, from the visitor's address.
func (s *Server) doorHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = deploy.NormalSelfHost(host)
		via, ok := s.doorVia(r.Context(), host)
		if !ok {
			writeProblem(w, http.StatusMisdirectedRequest, "not_published", "Kild is not served at this name",
				fmt.Sprintf("%s is not one of the names Kild is served at through a tunnel (net.publish.kild.hosts), so this door does not answer it. "+
					"Turn it on in Settings › Networking › Publishing, or open Kild at its own address.", host))
			return
		}
		want := deploy.ExposureToken(s.cfg, via)
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(router.ExposureHeader)), []byte(want)) != 1 {
			writeProblem(w, http.StatusMisdirectedRequest, "not_through_tunnel", "Not through Kild's tunnel",
				fmt.Sprintf("Kild is served at %s through %s, and this request did not come through it: it came straight to the router or the tunnel door, or through another tunnel. "+
					"Open https://%s, or Kild at its own address. If this was the tunnel, its origin front is out of date: restart %s in Settings › Components.", host, via, host, via))
			return
		}
		ip := r.Header.Get(router.ClientIPHeader)
		if a := net.ParseIP(strings.TrimSpace(ip)); a != nil {
			ip = a.String()
		} else {
			ip = ""
		}
		// Normalised so every reader agrees, with or without server.http.trust_forwarded.
		for _, k := range []string{"X-Real-IP", "X-Forwarded-For", router.ExposureHeader, router.ClientIPHeader} {
			r.Header.Del(k)
		}
		if ip != "" {
			r.RemoteAddr = net.JoinHostPort(ip, "0")
			r.Header.Set("X-Forwarded-For", ip)
		}
		r.Header.Set("X-Forwarded-Proto", "https") // the tunnel ended TLS: Secure cookies, https callbacks
		next.ServeHTTP(w, r)
	})
}

// KildServe is Kild's own name through one exposure.
type KildServe struct {
	Via         string   `json:"via" doc:"The exposure instance id."`
	Name        string   `json:"name"`
	Kind        string   `json:"kind" enum:"cf,ts"`
	Component   string   `json:"component" doc:"n/cf or n/ts."`
	Enabled     bool     `json:"enabled"`
	Host        string   `json:"host" doc:"The name Kild is served at through it; empty: off."`
	URL         string   `json:"url,omitempty" doc:"https://<host>."`
	Suffixes    []string `json:"suffixes" doc:"Names it can publish end in one of these (n/cf: the zone; n/ts: the tailnet's MagicDNS name). Empty: not known yet."`
	Wildcard    string   `json:"wildcard,omitempty" doc:"n/cf: the base of its wildcard (apps.example.com); a name one label under it needs no DNS record of its own."`
	Suggested   string   `json:"suggested,omitempty" doc:"A name to offer: kild under the wildcard or the zone; on Tailscale this machine's own name, which needs no Tailscale Service."`
	Reach       string   `json:"reach" enum:"internet,tailnet" doc:"Who can open the sign-in page once it is on: the internet (Cloudflare Tunnel, Tailscale Funnel) or devices on the tailnet."`
	State       string   `json:"state" enum:"off,pending,ready,error,unknown"`
	Message     string   `json:"message,omitempty" doc:"What is missing and how to fix it."`
	IsPublicURL bool     `json:"isPublicUrl" doc:"server.public_url is this address: links in notifications and sign-in callbacks use it."`
}

// KildServing is where Kild's own dashboard and API are served through tunnels.
type KildServing struct {
	Items        []KildServe `json:"items" doc:"Every n/cf and n/ts instance."`
	PublicURL    string      `json:"publicUrl" doc:"server.public_url in effect; empty: links use the address a request came to."`
	ExposureOnly bool        `json:"exposureOnly" doc:"net.publish.exposure_only: services' tunnel names answer only through their tunnel. Kild's own names always do (its tunnel door checks the exposure's token itself)."`
}

func (s *Server) publicURL() string {
	if _, ok := config.Lookup(publicURLKey); !ok {
		return ""
	}
	v, _ := s.cfg.Resolve(publicURLKey, config.Instance).Value.(string)
	return strings.TrimRight(strings.TrimSpace(v), "/")
}

// kildServing reads the names, each exposure and what it reports of Kild's route.
func (s *Server) kildServing(ctx context.Context) (KildServing, error) {
	out := KildServing{Items: []KildServe{}, PublicURL: s.publicURL(), ExposureOnly: deploy.SetExposureOnly.Get(s.cfg, config.Instance)}
	insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
	if err != nil {
		return out, err
	}
	hosts := map[string]string{}
	for _, h := range s.deploy.SelfHosts() {
		hosts[h.Via] = h.Host
	}
	machine, asked := "", false // this machine's tailnet name, read once and only when it is offered
	for _, ci := range insts {
		if !deploy.IsExposure(ci) {
			continue
		}
		ev := ExposureView{ID: ci.ID, HostSuffixes: []string{}, Routes: []ExposureRouteView{}, Bases: []string{}, Problems: []PublishProblem{}}
		if ci.Enabled {
			s.fillExposure(ctx, &ev)
		}
		k := KildServe{Via: ci.ID, Name: ci.Name, Kind: deploy.PublishKind(ci), Component: ci.Component, Enabled: ci.Enabled, Host: hosts[ci.ID],
			Suffixes: ev.HostSuffixes, Wildcard: strings.TrimPrefix(ev.Wildcard, "*."), Reach: "internet", State: "off"}
		if k.Kind == "ts" {
			var c struct {
				Funnel bool `json:"funnel"`
			}
			if json.Unmarshal(ci.Config, &c) != nil || !c.Funnel {
				k.Reach = "tailnet"
			}
		}
		switch {
		case k.Host != "":
		case k.Kind == "cf" && k.Wildcard != "":
			k.Suggested = "kild." + k.Wildcard
		case k.Kind == "cf" && len(k.Suffixes) > 0:
			k.Suggested = "kild." + k.Suffixes[0]
		case k.Kind == "ts" && ci.Enabled:
			if !asked {
				asked = true
				if st, err := doctorProbe().TailscaleStatus(ctx, doctor.TailscaleClient(s.cfg)); err == nil {
					machine = st.FQDN()
				}
			}
			k.Suggested = machine
		}
		if k.Host != "" {
			k.URL = "https://" + k.Host
			k.IsPublicURL = strings.EqualFold(out.PublicURL, k.URL)
			k.State, k.Message = "pending", "Waiting for the next route sync to hand the name to "+ci.Component+"."
			why := s.deploy.SelfProblem(ci.ID)
			switch {
			case !ci.Enabled:
				k.State, k.Message = "error", fmt.Sprintf("%s %s is disabled, so %s is not published. Enable it in Settings › Components, or turn this off.", ci.Component, ci.Name, k.Host)
			case why != "":
				k.State, k.Message = "error", why
			case ev.Unreachable != "":
				k.State, k.Message = "unknown", fmt.Sprintf("%s %s can't be asked: %s", ci.Component, ci.Name, ev.Unreachable)
			default:
				for _, r := range ev.Routes {
					if r.RouteID == deploy.SelfRouteID(ci.ID) {
						k.State, k.Message = r.State, r.Message
					}
				}
			}
		}
		out.Items = append(out.Items, k)
	}
	return out, nil
}

func kildProblem(err error) error {
	var pe *deploy.PublishError
	if errors.As(err, &pe) {
		return problem(http.StatusConflict, pe.Code, "Can't serve Kild there", pe.Msg)
	}
	return err
}

// setPublicURL points server.public_url at url, or removes the override when
// url is empty. It answers false when the setting is absent or set outside Kild.
func (s *Server) setPublicURL(ctx context.Context, url, by string) (bool, error) {
	if _, ok := config.Lookup(publicURLKey); !ok || s.cfg.Resolve(publicURLKey, config.Instance).Locked != "" {
		return false, nil
	}
	ref := config.Ref{Scope: config.ScopeInstance}
	var err error
	if url == "" {
		err = s.cfg.Reset(ref, publicURLKey)
	} else {
		err = s.cfg.Set(ref, publicURLKey, url, by)
	}
	if err != nil {
		return false, err
	}
	s.publishSetting(ctx, ref, publicURLKey)
	return true, nil
}

func (s *Server) registerPublishKild() {
	deploy.SelfEndpoint = s.selfEndpoint
	s.cfg.OnChange(func(_ config.Ref, key string) { // also set with `kild config set`: the routers hear of it at once
		if strings.HasPrefix(key, "net.publish.kild.") {
			s.deploy.ResyncRoutes()
		}
	})
	tags := []string{"Networking"}

	huma.Register(s.api, huma.Operation{OperationID: "get-publishing-kild", Method: http.MethodGet, Path: "/v1/publishing/kild", Tags: tags,
		Summary: "Where Kild itself is served through tunnels (admins)",
		Description: "Every n/cf and n/ts instance with the name Kild's own dashboard and API are served at through it (net.publish.kild.hosts), a name to offer, " +
			"who can reach it (the internet or the tailnet) and the state of its route as the exposure reports it, with what is missing and the fix."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body KildServing }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.kildServing(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body KildServing }{v}, nil
		})

	type kildPutIn struct {
		Body struct {
			Via          string `json:"via" doc:"The n/cf or n/ts instance id."`
			Host         string `json:"host" maxLength:"253" doc:"The name to serve Kild at through it (kild.apps.example.com). Empty: stop serving Kild through it."`
			Confirm      bool   `json:"confirm,omitempty" doc:"Required to turn it on or change the name: the sign-in page becomes reachable there."`
			DryRun       bool   `json:"dryRun,omitempty" doc:"Check the name only; change nothing."`
			SetPublicURL bool   `json:"setPublicUrl,omitempty" doc:"Also set server.public_url to https://<host>, so links in notifications and sign-in (SSO) callbacks use it."`
		}
	}
	type kildPutOut struct {
		Body struct {
			Serving   KildServing `json:"serving"`
			PublicURL string      `json:"publicUrlChange,omitempty" enum:"set,reset,locked," doc:"What happened to server.public_url: set to the new address, reset because it pointed at the name just turned off, or locked (set by instance.yaml or the environment, so not changed)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-publishing-kild", Method: http.MethodPut, Path: "/v1/publishing/kild", Tags: tags,
		Summary: "Serve Kild itself through a tunnel (admins)",
		Description: "Serves Kild's own dashboard and API at a name through a Cloudflare Tunnel (n/cf) or this host's Tailscale (n/ts), besides the address it listens on, or stops (empty host). " +
			"The name is checked first: its shape, that no service, function or sandbox port has it, that a router is enabled, and the exposure's own rules " +
			"(n/cf: inside the zone, not the apex, one level deep or under the wildcard; n/ts: one label on the tailnet). dryRun only checks. " +
			"Turning it on makes the sign-in page reachable from the internet (Cloudflare Tunnel, Tailscale Funnel) or the tailnet, so it needs confirm: true; " +
			"with Cloudflare, put a Cloudflare Access application in front of the name. Requests through it count as HTTPS (Secure cookies) and carry the visitor's address " +
			"(CF-Connecting-IP, or tailscaled's X-Forwarded-For, as the exposure's origin front read it from its own connector), which is trusted only there. Sessions belong to one address: signing in at the new name is a new session. " +
			"Audited (publishing.kild). The same list is the setting net.publish.kild.hosts (kild config set, unchecked)."},
		func(ctx context.Context, in *kildPutIn) (*kildPutOut, error) {
			p, ref, _, err := s.settingTarget(ctx, config.ScopeInstance, deploy.SetSelfHosts.Key, "")
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			via, host := strings.TrimSpace(b.Via), deploy.NormalSelfHost(b.Host)
			hosts := s.deploy.SelfHosts()
			old := ""
			for _, h := range hosts {
				if h.Via == via {
					old = h.Host
				}
			}
			if host != "" {
				if err := s.deploy.CheckSelf(ctx, via, host); err != nil {
					return nil, s.fail(kildProblem(err))
				}
			}
			out := &kildPutOut{}
			if !b.DryRun && (host != old || b.SetPublicURL) {
				if host != "" && host != old && !b.Confirm {
					return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
						fmt.Sprintf("Serving Kild at https://%s makes its sign-in page and API reachable there, from outside this machine's network. Repeat the request with \"confirm\": true to go ahead.", host))
				}
				if lock := s.cfg.Resolve(deploy.SetSelfHosts.Key, config.Instance).Locked; lock != "" {
					return nil, problem(http.StatusConflict, "setting_locked", "Set outside Kild",
						fmt.Sprintf("%s is set by %s, so it can't be changed here. Change it there and restart Kild, or remove it to manage the names in Settings.", deploy.SetSelfHosts.Key, lock))
				}
				var next []deploy.SelfHost
				found := false
				for _, h := range hosts {
					if h.Via != via {
						next = append(next, h)
					} else if host != "" {
						next, found = append(next, deploy.SelfHost{Via: via, Host: host}), true
					}
				}
				if host != "" && !found {
					next = append(next, deploy.SelfHost{Via: via, Host: host})
				}
				if err := s.cfg.Set(ref, deploy.SetSelfHosts.Key, deploy.FormatSelfHosts(next), p.User.ID); err != nil {
					return nil, s.fail(err)
				}
				s.publishSetting(ctx, ref, deploy.SetSelfHosts.Key)
				switch {
				case host != "" && b.SetPublicURL:
					ok, err := s.setPublicURL(ctx, "https://"+host, p.User.ID)
					if err != nil {
						return nil, s.fail(err)
					}
					out.Body.PublicURL = map[bool]string{true: "set", false: "locked"}[ok]
				case old != "" && host != old && strings.EqualFold(s.publicURL(), "https://"+old):
					// Links must not keep pointing at a name that no longer answers.
					target := ""
					if host != "" {
						target = "https://" + host
					}
					ok, err := s.setPublicURL(ctx, target, p.User.ID)
					if err != nil {
						return nil, s.fail(err)
					}
					out.Body.PublicURL = map[bool]string{true: "reset", false: "locked"}[ok]
					if ok && target != "" {
						out.Body.PublicURL = "set"
					}
				}
				s.deploy.ResyncRoutes()
				_ = s.audit(ctx, p, evPublishingKild, map[string]any{"via": via, "host": host, "was": old, "publicUrl": out.Body.PublicURL})
			}
			if out.Body.Serving, err = s.kildServing(ctx); err != nil {
				return nil, s.fail(err)
			}
			return out, nil
		})
}
