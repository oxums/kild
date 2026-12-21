package waf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	crs "github.com/corazawaf/coraza-coreruleset/crs/v4"
	"github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/types"

	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
)

func init() { gate.RegisterCheck(gate.WAFCheck, gate.OrderWAF, newCheck) }

// Limits a router checks again (the core validates first, D296).
const (
	maxInspect   = 64 << 20 // the largest body kept in memory for inspection
	maxThreshold = 10_000
)

// Errors counts engine errors and panics in this process (each also reaches
// the access line as "waf-error").
var Errors atomic.Int64

// Parse decodes and checks a route's WAF config, with defaults filled.
var mediaType = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]*/[a-z0-9][a-z0-9!#$&^_.+-]*$`)

// ContentTypes reports whether s is a space-separated list of media types
// (empty is the Core Rule Set's own list).
func ContentTypes(s string) bool {
	for _, t := range strings.Fields(s) {
		if !mediaType.MatchString(t) {
			return false
		}
	}
	return true
}

func Parse(raw json.RawMessage) (*gate.WAFConfig, error) {
	var c gate.WAFConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("the WAF config is not valid JSON: %w", err)
	}
	c.Defaults()
	switch {
	case c.Mode != gate.WAFDetect && c.Mode != gate.WAFBlock:
		return nil, fmt.Errorf("WAF mode %q is unknown (detect or block)", c.Mode)
	case c.Paranoia < 1 || c.Paranoia > 4:
		return nil, fmt.Errorf("WAF paranoia level %d is out of range (1 to 4)", c.Paranoia)
	case c.Threshold < 1 || c.Threshold > maxThreshold:
		return nil, fmt.Errorf("WAF threshold %d is out of range (1 to %d)", c.Threshold, maxThreshold)
	case c.InspectBytes < 1 || c.InspectBytes > maxInspect:
		return nil, fmt.Errorf("WAF body inspection limit %d is out of range (1 to %d bytes)", c.InspectBytes, maxInspect)
	case c.OnOversize != gate.WAFPass && c.OnOversize != gate.WAFBlock, c.OnError != gate.WAFPass && c.OnError != gate.WAFBlock:
		return nil, errors.New("WAF onOversize and onError take pass or block")
	case strings.Trim(c.Methods, "ABCDEFGHIJKLMNOPQRSTUVWXYZ ") != "":
		return nil, fmt.Errorf("WAF allowed methods %q: only upper-case method names separated by spaces", c.Methods)
	case !ContentTypes(c.ContentTypes):
		return nil, fmt.Errorf("WAF allowed content types %q: only lower-case media types separated by spaces, like application/json text/plain", c.ContentTypes)
	}
	return &c, nil
}

// Directives is the SecLang an engine is compiled from: Coraza's body
// processors for JSON and XML (from coraza.conf-recommended), the CRS setup
// with the paranoia level, threshold and methods, then the CRS request
// rules. Response rules are left out: responses are never inspected.
func Directives(c *gate.WAFConfig) string {
	var b strings.Builder
	limit := strconv.Itoa(c.InspectBytes + 1) // one over: a body of exactly InspectBytes is not "over the limit"
	b.WriteString("SecRuleEngine On\nSecRequestBodyAccess On\nSecResponseBodyAccess Off\nSecAuditEngine Off\n")
	b.WriteString("SecRequestBodyLimit " + limit + "\nSecRequestBodyInMemoryLimit " + limit + "\nSecRequestBodyLimitAction ProcessPartial\n")
	b.WriteString(`SecRule REQUEST_HEADERS:Content-Type "^[^a-z]*(?:application(?:/soap\+|/)|text/)xml" "id:200000,phase:1,t:none,t:lowercase,pass,nolog,ctl:requestBodyProcessor=XML"` + "\n")
	b.WriteString(`SecRule REQUEST_HEADERS:Content-Type "^[^a-z]*application/json" "id:200001,phase:1,t:none,t:lowercase,pass,nolog,ctl:requestBodyProcessor=JSON"` + "\n")
	b.WriteString(`SecRule REQUEST_HEADERS:Content-Type "^[^a-z]*application/[^\s;,]*[+]json" "id:200006,phase:1,t:none,t:lowercase,pass,nolog,ctl:requestBodyProcessor=JSON"` + "\n")
	b.WriteString("Include @crs-setup.conf.example\n")
	fmt.Fprintf(&b, "SecAction \"id:900000,phase:1,pass,t:none,nolog,setvar:tx.blocking_paranoia_level=%d\"\n", c.Paranoia)
	fmt.Fprintf(&b, "SecAction \"id:900110,phase:1,pass,t:none,nolog,setvar:tx.inbound_anomaly_score_threshold=%d,setvar:tx.outbound_anomaly_score_threshold=4\"\n", c.Threshold)
	if m := strings.Join(strings.Fields(c.Methods), " "); m != "" {
		fmt.Fprintf(&b, "SecAction \"id:900200,phase:1,pass,t:none,nolog,setvar:'tx.allowed_methods=%s'\"\n", m)
	}
	if ts := strings.Fields(c.ContentTypes); len(ts) > 0 {
		fmt.Fprintf(&b, "SecAction \"id:900220,phase:1,pass,t:none,nolog,setvar:'tx.allowed_request_content_type=|%s|'\"\n", strings.Join(ts, "| |"))
	}
	b.WriteString("Include @owasp_crs/REQUEST-*.conf\n")
	b.WriteString(testDirectives)
	return b.String()
}

// testDirectives are appended by tests (a bad directive).
var testDirectives string

// ---- engines ----

type entry struct {
	once sync.Once
	waf  coraza.WAF
	err  error
	used uint64
}

// engines are the compiled rule sets by EngineKey, at most MaxEngines; the
// least recently used is dropped first (routes still holding it keep it
// until their config changes).
var engines = struct {
	sync.Mutex
	m    map[string]*entry
	tick uint64
}{m: map[string]*entry{}}

// Engine returns the compiled engine for a config, building it once.
// Compiling the rule set takes a while (see BenchmarkCompile), so n/caddy
// calls Prepare while a new config is provisioned, before it serves.
func Engine(c *gate.WAFConfig) (coraza.WAF, error) {
	key := c.EngineKey()
	engines.Lock()
	e := engines.m[key]
	if e == nil {
		e = &entry{}
		engines.m[key] = e
		for len(engines.m) > max(c.MaxEngines, 1) {
			oldest := ""
			for k, x := range engines.m {
				if x != e && (oldest == "" || x.used < engines.m[oldest].used) {
					oldest = k
				}
			}
			delete(engines.m, oldest)
		}
	}
	engines.tick++
	e.used = engines.tick
	engines.Unlock()
	e.once.Do(func() {
		e.waf, e.err = coraza.NewWAF(coraza.NewWAFConfig().WithRootFS(crs.FS).WithDirectives(Directives(c)))
		if e.err != nil {
			e.err = fmt.Errorf("the WAF rule set did not compile (%w); the router keeps its previous configuration", e.err)
			engines.Lock()
			if engines.m[key] == e {
				delete(engines.m, key)
			}
			engines.Unlock()
		}
	})
	return e.waf, e.err
}

// Engines is how many compiled rule sets this process keeps.
func Engines() int {
	engines.Lock()
	defer engines.Unlock()
	return len(engines.m)
}

// Prepare compiles the engine of a gate config's waf check, if it has one,
// so a config that cannot compile is refused before it serves (n/caddy
// fails the reload and keeps the running config, D297).
func Prepare(gateJSON string) error {
	cfg, err := gate.Parse(gateJSON)
	if err != nil || cfg == nil || cfg.Checks[gate.WAFCheck] == nil {
		return nil // the gate reports these itself
	}
	c, err := Parse(cfg.Checks[gate.WAFCheck])
	if err != nil {
		return err
	}
	_, err = Engine(c)
	return err
}

// ---- the check ----

type check struct {
	cfg *gate.WAFConfig
	waf coraza.WAF
}

func newCheck(raw json.RawMessage) (gate.Check, error) {
	c, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	w, err := Engine(c)
	if err != nil {
		return nil, err
	}
	return &check{cfg: c, waf: w}, nil
}

// remover is Coraza's transaction, which skips rules per transaction (the
// ctl:ruleRemoveById action uses it); not on the public interface.
type remover interface{ RemoveRuleByID(id int) }

// Decide inspects the request: its line, headers and, up to the limit, its
// body. In block mode a request over the anomaly threshold gets 403; in
// detect mode it carries on and the access line names the rules.
func (k *check) Decide(r *gate.Request) (ans *router.GateAnswer) {
	if r.HTTP == nil {
		return refuse(r, http.StatusServiceUnavailable, "waf_unavailable",
			"Kild: this router cannot run the web application firewall, which needs the request body. Serve this service through n/caddy (Settings › Components), or turn the firewall off in the service's Router tab.")
	}
	if r.Config != nil && r.Config.IsReserved(r.HTTP.URL.Path) {
		return nil // Kild's own pages (/.kild/) are not the app's
	}
	defer func() {
		if p := recover(); p != nil {
			ans = k.failed(r, fmt.Errorf("panic: %v", p))
		}
	}()
	rules, hit, oversize, err := k.inspect(r)
	switch {
	case oversize:
		return refuse(r, http.StatusRequestEntityTooLarge, "waf_body_too_large",
			fmt.Sprintf("Kild: the request body is larger than the firewall inspects (%d bytes), and this service blocks such requests. Send a smaller body, or the service's owner can set waf.body.on_oversize to pass.", k.cfg.InspectBytes))
	case err != nil:
		return k.failed(r, err)
	case !hit:
		return nil
	}
	ids := make([]string, 0, len(rules))
	for _, id := range rules {
		ids = append(ids, strconv.Itoa(id))
	}
	if k.cfg.Mode != gate.WAFBlock {
		return &router.GateAnswer{Tag: "waf", Rule: "waf-detect:" + strings.Join(ids, ","), Effect: "the firewall would block it (detect only): rules " + strings.Join(ids, ", ")}
	}
	a := refuse(r, http.StatusForbidden, "waf_blocked",
		"Kild: this request was blocked by the service's web application firewall because it looks like an attack. If it is a normal request, tell the site's owner the time and address: they can add an exclusion in the HTTP logs.")
	a.Rule = "waf:" + strings.Join(ids, ",")
	a.Effect = "blocked by the firewall: rules " + strings.Join(ids, ", ")
	return a
}

// failed applies waf.on_error to an engine error or panic.
func (k *check) failed(r *gate.Request, err error) *router.GateAnswer {
	Errors.Add(1)
	if k.cfg.OnError == gate.WAFBlock {
		a := refuse(r, http.StatusServiceUnavailable, "waf_error",
			"Kild: the web application firewall could not check this request, and this service blocks requests it cannot check. Try again; if it keeps happening the service's owner can find \"waf-error\" in the HTTP logs.")
		a.Rule, a.Headers["Retry-After"] = "waf-error", "5"
		return a
	}
	return &router.GateAnswer{Tag: "waf", Rule: "waf-error", Effect: "the firewall failed (" + err.Error() + "): carries on (waf.on_error pass)"}
}

func refuse(r *gate.Request, status int, code, msg string) *router.GateAnswer {
	h := map[string]string{"Cache-Control": "no-store", "Content-Type": "text/plain; charset=utf-8"}
	body := msg + "\n"
	if strings.Contains(r.Header.Get("Accept"), "json") {
		h["Content-Type"] = "application/json"
		b, _ := json.Marshal(map[string]string{"error": code, "message": strings.TrimPrefix(msg, "Kild: ")})
		body = string(b) + "\n"
	}
	return &router.GateAnswer{Status: status, Headers: h, Body: body, Tag: "waf"}
}

// testHook runs at the start of inspect (tests make it panic).
var testHook func()

// inspect runs one transaction. hit: over the anomaly threshold. The body
// is read up to InspectBytes and put back in front of what was not read,
// so the service gets it whole and nothing past the limit is buffered.
func (k *check) inspect(r *gate.Request) (rules []int, hit, oversize bool, err error) {
	if testHook != nil {
		testHook()
	}
	req := r.HTTP
	tx := k.waf.NewTransaction()
	defer func() { _ = tx.Close() }()
	if ex := k.cfg.Excluded(r.Path); len(ex) > 0 {
		rm, ok := tx.(remover)
		if !ok {
			return nil, false, false, errors.New("this Coraza build cannot skip rules per request")
		}
		for _, id := range ex {
			rm.RemoveRuleByID(id)
		}
	}
	tx.ProcessConnection(r.IP, 0, "", 0)
	tx.ProcessURI(req.URL.RequestURI(), req.Method, req.Proto)
	for name, vs := range req.Header {
		for _, v := range vs {
			tx.AddRequestHeader(name, v)
		}
	}
	if req.Host != "" {
		tx.AddRequestHeader("Host", req.Host)
		tx.SetServerName(r.Host)
	}
	for _, te := range req.TransferEncoding {
		tx.AddRequestHeader("Transfer-Encoding", te)
	}
	// Go keeps a known length in ContentLength; CRS 920180 looks for the header.
	if req.ContentLength > 0 && req.Header.Get("Content-Length") == "" {
		tx.AddRequestHeader("Content-Length", strconv.FormatInt(req.ContentLength, 10))
	}
	it := tx.ProcessRequestHeaders()
	upgrade := strings.EqualFold(req.Header.Get("Upgrade"), "websocket")
	if it == nil && !upgrade && req.Body != nil && req.Body != http.NoBody && tx.IsRequestBodyAccessible() {
		buf, over := head(req, k.cfg.InspectBytes)
		if over && k.cfg.OnOversize == gate.WAFBlock {
			return nil, false, true, nil
		}
		if len(buf) > 0 {
			if it, _, err = tx.WriteRequestBody(buf); err != nil {
				return nil, false, false, err
			}
		}
	}
	if it == nil {
		if it, err = tx.ProcessRequestBody(); err != nil {
			return nil, false, false, err
		}
	}
	return matched(tx, k.cfg.MaxLogRules), it != nil, false, nil
}

// head reads up to n bytes of the body (one more to know whether it is
// longer) and puts them back in front of the rest. A read error (the
// client went away, or the body is over router.body.max_bytes) leaves what
// was read to inspect; the service's next read gets the same error, so it
// answers as it would without a WAF (413 for the limit).
func head(req *http.Request, n int) (buf []byte, over bool) {
	b := make([]byte, n+1)
	got, _ := io.ReadFull(req.Body, b)
	b = b[:got]
	req.Body = rebody{io.MultiReader(bytes.NewReader(b), req.Body), req.Body}
	if got > n {
		return b[:n], true
	}
	return b, false
}

type rebody struct {
	io.Reader
	io.Closer
}

// matched is the detection rules that matched, in order, at most max.
func matched(tx types.Transaction, limit int) []int {
	var out []int
	for _, m := range tx.MatchedRules() {
		id := m.Rule().ID()
		if Detection(id) && m.Message() != "" && !slices.Contains(out, id) {
			out = append(out, id)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}
