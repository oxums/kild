package api

// A language model that runs as a service of Kild, as an AI provider (D381).
// The provider's API URL is kild://<environment>/<service>:<port>/v1. Its
// plugin is a program of its own with no way into a private network, and a
// service's address changes with every deployment, move and sleep. So the
// plugin gets an address of this machine instead, and each request goes to
// where the service is at that moment, and wakes it. Other programs here can
// open that address too, so it asks for a header that is good for this one
// service. The URL itself is no secret: a provider's errors name it.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oxums/kild/core/activator"
	"github.com/oxums/kild/core/deploy"
)

const (
	serviceScheme = "kild"
	serviceHeader = "X-Kild-Service-Link"
	// A list of models is asked for by a plugin that gives up after 15 s (listTimeoutSeconds).
	// It hears before that that the service is still starting, and not that nothing answered.
	serviceListWait = 10 * time.Second
)

// serviceTransport opens the connections to services. HTTP_PROXY is not for them: a
// proxy has no way into a private network, and would read what people ask.
var serviceTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}()

func (s *Server) initServiceLinks() {
	if s.host == nil {
		return
	}
	l := &serviceLinks{key: []byte(rand.Text()), address: s.deploy.Address, wait: func() time.Duration { return deploy.WakeTimeout(s.cfg) }}
	s.host.SetGiven(l.given)
}

// serviceLinks leads from addresses on this machine to services.
type serviceLinks struct {
	key     []byte // new with every start of Kild, like the port
	address func(ctx context.Context, env, res string, port int) (string, error)
	wait    func() time.Duration // for a service that sleeps

	mu   sync.Mutex
	base string // http://127.0.0.1:<port>, once something needs it
}

// pass is the header's value for a service, "<environment>/<service>:<port>".
func (l *serviceLinks) pass(target string) string {
	h := hmac.New(sha256.New, l.key)
	h.Write([]byte(target))
	return hex.EncodeToString(h.Sum(nil))
}

// ofService: the provider with these settings asks a service of this Kild.
func ofService(cfg json.RawMessage) bool {
	var c struct {
		BaseURL string `json:"baseUrl"`
	}
	return json.Unmarshal(cfg, &c) == nil && strings.HasPrefix(c.BaseURL, serviceScheme+"://")
}

// given replaces a provider's kild:// API URL by one that its plugin can open.
func (l *serviceLinks) given(component string, cfg json.RawMessage) json.RawMessage {
	var c struct {
		BaseURL string           `json:"baseUrl"`
		Headers []map[string]any `json:"headers"`
	}
	if !strings.HasPrefix(component, "ai/") || json.Unmarshal(cfg, &c) != nil {
		return cfg
	}
	at, ok := strings.CutPrefix(c.BaseURL, serviceScheme+"://")
	if !ok {
		return cfg
	}
	env, rest, _ := strings.Cut(at, "/")
	service, _, _ := strings.Cut(rest, "/")
	base, err := l.listen()
	if err != nil {
		slog.Error("no address for a model that runs as a service", "service", service, "err", err)
		return cfg
	}
	var m map[string]any
	if json.Unmarshal(cfg, &m) != nil {
		return cfg
	}
	m["baseUrl"] = base + "/" + at
	m["headers"] = append(c.Headers, map[string]any{"name": serviceHeader, "value": l.pass(env + "/" + service)})
	out, err := json.Marshal(m)
	if err != nil {
		return cfg
	}
	return out
}

func (l *serviceLinks) listen() (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.base == "" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", err
		}
		l.base = "http://" + ln.Addr().String()
		go func() { // as long as Kild runs
			_ = (&http.Server{Handler: l, ReadHeaderTimeout: 10 * time.Second}).Serve(ln)
		}()
	}
	return l.base, nil
}

func (l *serviceLinks) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	env, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	service, path, _ := strings.Cut(rest, "/")
	if !hmac.Equal([]byte(r.Header.Get(serviceHeader)), []byte(l.pass(env+"/"+service))) {
		http.NotFound(w, r)
		return
	}
	res, p, _ := strings.Cut(service, ":")
	port, err := strconv.ParseUint(p, 10, 16)
	if err != nil {
		modelDown(w, http.StatusFailedDependency, "the API URL of a service of Kild is kild://ENVIRONMENT/SERVICE:PORT/v1, with the two ids. Choose Use as Kild's assistant in the service's menu, which fills it in")
		return
	}
	wait := l.wait()
	if r.Method == http.MethodGet {
		wait = min(wait, serviceListWait) // the service goes on waking up
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	addr, err := l.address(ctx, env, res, int(port))
	cancel()
	if err != nil {
		slog.Warn("the service that runs a model of the assistant cannot be asked", "service", res, "err", err)
		modelDown(w, http.StatusFailedDependency, asleep(err))
		return
	}
	(&httputil.ReverseProxy{
		Transport:     serviceTransport,
		FlushInterval: -1, // an answer arrives word by word
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL = &url.URL{Scheme: "http", Host: addr, Path: "/" + path, RawQuery: p.In.URL.RawQuery}
			p.Out.Host = addr
			p.Out.Header.Del(serviceHeader)
		},
		ModifyResponse: func(res *http.Response) error {
			if res.StatusCode/100 == 3 { // the plugin would follow it from this machine, to where the service itself cannot go
				return errors.New("it leads to another address, and Kild does not follow that")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if op := (*net.OpError)(nil); errors.As(err, &op) {
				err = op.Err // without the service's private address
			}
			modelDown(w, http.StatusBadGateway, "the service that runs this model does not answer on port "+p+" ("+err.Error()+"). It may still be loading the model: see its logs")
		},
	}).ServeHTTP(w, r)
}

// asleep says why a service cannot be asked to somebody who may not know what runs here: no names and no logs.
func asleep(err error) string {
	var f *activator.Failure
	switch {
	case errors.Is(err, deploy.ErrNotServing):
		return "the service that runs this model is not running. Deploy it, or choose another API URL for this provider in Settings, AI"
	case errors.Is(err, deploy.ErrStillWaking), errors.Is(err, context.DeadlineExceeded):
		return "the service that runs this model was asleep and is still starting. Ask again in a moment"
	case errors.As(err, &f) && f.Visitor != "":
		return "the service that runs this model did not wake up. " + strings.TrimSuffix(f.Visitor, ".") + ". Its own page says more"
	}
	return "the service that runs this model cannot be reached. Its own page and Kild's log say why"
}

// modelDown answers the way OpenAI's API tells of an error, which is what a provider's plugin shows.
func modelDown(w http.ResponseWriter, status int, why string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": why, "type": "service_unavailable"}})
}
