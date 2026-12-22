package challenge

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/router/gate"
)

// maxClearanceAge is the clearance cookie's Max-Age: the longest clearance a
// rule may ask for (router rules allow 30 days). The rule's own lifetime is
// checked by the gate from the issue time inside the signed value.
const maxClearanceAge = 30 * 24 * time.Hour

// request is one reserved-path request with what the router told us.
type request struct {
	r         *http.Request
	project   string
	resource  string
	clientIP  string
	https     bool
	reserved  string
	workspace string
	chain     config.Chain
	home      string // where the clearance cookie belongs
}

// ServeHTTP is the reserved-path server (router.reserved_bind). Only routers
// reach it: a request without the token gets 404, as if nothing were there.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(gate.HeaderToken)), []byte(s.token)) != 1 {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get(gate.HeaderClientIP) == gate.RouteIP && TCPAddress != nil { // a TCP address's own route (D325), not a reserved path
		TCPAddress(w, r)
		return
	}
	v := Visit{Project: r.Header.Get(gate.HeaderProject), Resource: r.Header.Get(gate.HeaderResource),
		ClientIP: r.Header.Get(gate.HeaderClientIP), HTTPS: r.Header.Get(gate.HeaderProto) == "https", Host: r.Host,
		Reserved: "/" + strings.Trim(edge.SetReservedPath.Get(s.cfg, config.Instance), "/"), Chain: config.Chain{{Scope: config.ScopeInstance}}}
	if v.Project != "" {
		if p, err := s.st.GetProject(r.Context(), v.Project); err == nil {
			v.Workspace = p.WorkspaceID
			v.Chain = edge.ChainEnv(p.WorkspaceID, p.ID, "")
		}
	}
	s.ServeVisit(w, r, v)
}

// TCPAddress serves the requests of TCP addresses' own routes (core/tcphttp,
// set by the API); nil: they are answered as reserved paths, that is, 404.
var TCPAddress func(w http.ResponseWriter, r *http.Request)

// ServeVisit serves a request under v.Reserved. The caller vouches for v.
func (s *Service) ServeVisit(w http.ResponseWriter, r *http.Request, v Visit) {
	q := &request{r: r, project: v.Project, resource: v.Resource, clientIP: v.ClientIP, https: v.HTTPS, reserved: v.Reserved, workspace: v.Workspace, chain: v.Chain,
		home: v.CookiePath + "/"}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	switch rest := strings.TrimPrefix(r.URL.Path, q.reserved); {
	case rest == "/challenge" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.page(w, q)
	case rest == "/challenge/verify" && r.Method == http.MethodPost:
		s.verify(w, q)
	case strings.HasPrefix(rest, "/challenge/cap/") && r.Method == http.MethodPost:
		s.proxy(w, q, strings.TrimPrefix(rest, "/challenge/cap/"))
	case strings.HasPrefix(rest, "/access/") && AccessPages != nil: // sign-in and share links (core/access, D199)
		v.Path = strings.TrimPrefix(rest, "/access")
		AccessPages(w, r, v)
	default:
		s.render(w, http.StatusNotFound, pageData{Title: "Nothing here", Message: "Kild reserves " + q.reserved + " on this site for its own pages, and this is not one of them.", Home: true})
	}
}

// Visit is a reserved-path request as the router described it.
type Visit struct {
	Project, Resource, ClientIP, Reserved, Workspace, Host string
	Path                                                   string // after <reserved>/access
	// CookiePath is where the cookies of a visit belong: "" is the whole host,
	// /tcp/<id> a TCP address under Kild's own (D327).
	CookiePath string
	HTTPS      bool
	Chain      config.Chain
}

// AccessPages serves <reserved>/access/* (core/access); nil: not found.
var AccessPages func(w http.ResponseWriter, r *http.Request, v Visit)

// SafeRedirect keeps rd only when it is a path on this host outside the
// reserved path (the sign-in page, <reserved>/access/login, and the page that
// lets kild-tcp in excepted, so a challenge or a sign-in can lead back to them); anything else (another host, a scheme,
// //host, a backslash trick, control characters) becomes "/".
func SafeRedirect(rd, reserved string) string {
	if rd == "" || rd[0] != '/' || strings.HasPrefix(rd, "//") || strings.ContainsAny(rd, "\\\r\n\t\x00") {
		return "/"
	}
	u, err := url.Parse(rd)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	if reserved != "" && (u.Path == reserved || strings.HasPrefix(u.Path, reserved+"/")) && !slices.Contains([]string{"/access/login", "/access/share", "/access/tcp/authorize"}, strings.TrimPrefix(u.Path, reserved)) {
		return "/"
	}
	return rd
}

func (s *Service) cookie(q *request, name, value, path string, maxAge time.Duration) *http.Cookie {
	c := &http.Cookie{Name: name, Value: value, Path: path, HttpOnly: true, Secure: q.https, SameSite: http.SameSiteLaxMode}
	if maxAge < 0 {
		c.MaxAge = -1
	} else {
		c.MaxAge = int(maxAge / time.Second)
	}
	return c
}

// page serves the challenge page with Cap's widget and a fresh nonce cookie.
func (s *Service) page(w http.ResponseWriter, q *request) {
	ctx := q.r.Context()
	rd := SafeRedirect(q.r.URL.Query().Get("rd"), q.reserved)
	p, err := s.Effective(ctx, s.st, q.workspace, q.project)
	if err != nil {
		s.log.Warn("challenge page: provider", "project", q.project, "err", err)
	}
	if p == nil || err != nil || !s.breaker(p.URL).ready(s.now()) {
		s.unreachable(w, q, p, rd, "no challenge provider is linked")
		return
	}
	nonce := randomHex(16)
	http.SetCookie(w, s.cookie(q, gate.NonceCookie, nonce, q.reserved+"/challenge", SetPageTTL.Get(s.cfg, config.Instance)))
	s.render(w, http.StatusOK, pageData{Title: "Checking your browser", Widget: true, Nonce: nonce, Redirect: rd,
		Checkbox: q.r.URL.Query().Get("m") == "checkbox", Script: SetWidgetScript.Get(s.cfg, config.Instance),
		Endpoint: q.reserved + "/challenge/cap/", Action: q.reserved + "/challenge/verify",
		Message: "This site checks that visitors are people before letting them in. It takes a moment and needs no input from you."})
}

// verify checks the nonce, asks Cap about the token and sets the clearance.
func (s *Service) verify(w http.ResponseWriter, q *request) {
	r := q.r
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		s.render(w, http.StatusBadRequest, pageData{Title: "That did not work", Message: "The form could not be read (" + err.Error() + "). Go back and try once more.", Retry: q.reserved + "/challenge"})
		return
	}
	rd := SafeRedirect(r.PostForm.Get("rd"), q.reserved)
	retry := q.reserved + "/challenge?rd=" + url.QueryEscape(rd)
	ck, err := r.Cookie(gate.NonceCookie)
	if err != nil || ck.Value == "" {
		// The page set the cookie and the browser did not send it back:
		// cookies are off, so another round would loop.
		s.render(w, http.StatusBadRequest, pageData{Title: "Cookies are needed", Message: "This site lets visitors in with a cookie once they pass a quick check, and your browser did not keep the one it was sent. Allow cookies for this site (or leave private mode that blocks them), then try again.", Retry: retry})
		return
	}
	if subtle.ConstantTimeCompare([]byte(ck.Value), []byte(r.PostForm.Get("nonce"))) != 1 {
		s.render(w, http.StatusForbidden, pageData{Title: "This check expired", Message: "The check was started in another tab or too long ago. Start it again.", Retry: retry})
		return
	}
	http.SetCookie(w, s.cookie(q, gate.NonceCookie, "", q.reserved+"/challenge", -1)) // single use
	ctx := r.Context()
	p, err := s.Effective(ctx, s.st, q.workspace, q.project)
	if err != nil || p == nil {
		s.unreachable(w, q, p, rd, "no challenge provider is linked")
		return
	}
	ok, why, err := s.siteverify(ctx, p, r.PostForm.Get("cap-token"))
	if err != nil {
		s.unreachable(w, q, p, rd, err.Error())
		return
	}
	if !ok {
		s.render(w, http.StatusForbidden, pageData{Title: "Let's try that again", Message: "The check did not go through (" + why + "). This happens when a check is reused or interrupted. Try again.", Retry: retry})
		return
	}
	s.clear(w, q, rd)
}

// clear sets the clearance cookie and returns to rd.
func (s *Service) clear(w http.ResponseWriter, q *request, rd string) {
	keys, err := s.Keys(q.r.Context(), []string{q.project})
	ks := keys[q.project]
	if err != nil || len(ks) == 0 {
		s.render(w, http.StatusServiceUnavailable, pageData{Title: "Kild could not finish", Message: "The site's signing keys could not be read, so Kild cannot remember that you passed. Try again in a minute; if it lasts, the site's owner should check the Kild server log.", Retry: q.reserved + "/challenge?rd=" + url.QueryEscape(rd)})
		return
	}
	now := s.now()
	c := gate.Clearance{Resource: "*", Issued: now.Unix(), Address: gate.AddressTag(ks[0], q.clientIP)}
	http.SetCookie(w, s.cookie(q, gate.ClearanceCookie, gate.Sign(ks[0], c.String(), now.Add(maxClearanceAge)), q.home, maxClearanceAge))
	http.Redirect(w, q.r, rd, http.StatusSeeOther)
}

// unreachable answers when Cap cannot be asked: pass (default) or a page.
func (s *Service) unreachable(w http.ResponseWriter, q *request, p *Binding, rd, why string) {
	if SetOnUnreachable.Get(s.cfg, q.chain) == "allow" {
		s.clear(w, q, rd)
		return
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(SetBreakerCooldown.Get(s.cfg, config.Instance)/time.Second)))
	s.render(w, http.StatusServiceUnavailable, pageData{Title: "Try again in a moment", Message: "This site checks visitors before letting them in, and the service that does the check is not answering right now (" + why + "). Try again in a minute.", Retry: q.reserved + "/challenge?rd=" + url.QueryEscape(rd)})
}

type siteverifyResponse struct {
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

// siteverify asks Cap whether token was solved. err: Cap could not be asked
// (counted by the breaker); ok false with why: Cap said no.
func (s *Service) siteverify(ctx context.Context, p *Binding, token string) (ok bool, why string, err error) {
	if token == "" {
		return false, "no answer came from the check", nil
	}
	b := s.breaker(p.URL)
	if !b.ready(s.now()) {
		return false, "", errors.New("the Cap provider failed several times in a row and is skipped for a while")
	}
	ctx, cancel := context.WithTimeout(ctx, SetVerifyTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	body, _ := json.Marshal(map[string]string{"secret": p.Secret, "response": token})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/"+url.PathEscape(p.SiteKey)+"/siteverify", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err == nil && res.StatusCode >= 500 {
		_ = res.Body.Close()
		err = fmt.Errorf("the Cap provider answered %s", res.Status)
	}
	if err != nil {
		s.failed(p, b, err)
		return false, "", fmt.Errorf("the Cap provider at %s could not be reached: %w", p.URL, err)
	}
	defer func() { _ = res.Body.Close() }()
	var sv siteverifyResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&sv); err != nil {
		s.failed(p, b, err)
		return false, "", fmt.Errorf("the Cap provider at %s answered something that is not its JSON (%v); check the provider URL", p.URL, err)
	}
	b.result(true, s.now(), 0, 0)
	if !sv.Success {
		why := sv.Error
		if why == "" {
			why = "Cap did not accept the answer"
		}
		if res.StatusCode == http.StatusForbidden || strings.Contains(strings.ToLower(why), "secret") {
			s.log.Warn("challenge: Cap refused the site key or secret; fix the challenge provider", "project", p.Scope.ID, "url", p.URL, "error", why)
		}
		return false, why, nil
	}
	return true, "", nil
}

// failed counts a failure and alerts once when the breaker opens.
func (s *Service) failed(p *Binding, b *breaker, err error) {
	if !b.result(false, s.now(), SetBreakerFailures.Get(s.cfg, config.Instance), SetBreakerCooldown.Get(s.cfg, config.Instance)) || s.notify == nil {
		return
	}
	n := notify.Notification{Event: "challenge.unreachable", Severity: notify.Warning, Title: "Cap is not answering",
		Body: fmt.Sprintf("Kild could not reach the challenge provider at %s (%v). Until it answers, visitors on challenged routes %s. Check that the Cap service is running and that the provider URL in Settings › Router › Challenge provider is right.",
			p.URL, err, map[string]string{"allow": "pass without a check", "block": "see a try-again page"}[SetOnUnreachable.Get(s.cfg, config.Instance)]),
		DedupKey: "challenge.unreachable:" + p.URL}
	if p.Scope.Kind == "project" {
		n.ProjectID = p.Scope.ID
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.notify.Send(ctx, n); err != nil {
			s.log.Warn("challenge: alert", "err", err)
		}
	}()
}

// proxy passes the widget's calls (challenge, redeem) on to Cap.
func (s *Service) proxy(w http.ResponseWriter, q *request, call string) {
	if call == "" || strings.Trim(call, "abcdefghijklmnopqrstuvwxyz-") != "" {
		http.NotFound(w, q.r)
		return
	}
	p, err := s.Effective(q.r.Context(), s.st, q.workspace, q.project)
	if err != nil || p == nil {
		http.Error(w, `{"error":"no challenge provider is linked"}`, http.StatusServiceUnavailable)
		return
	}
	b := s.breaker(p.URL)
	if !b.ready(s.now()) {
		http.Error(w, `{"error":"the challenge provider is not answering"}`, http.StatusServiceUnavailable)
		return
	}
	target, err := url.Parse(p.URL)
	if err != nil {
		http.Error(w, `{"error":"the challenge provider URL is not valid"}`, http.StatusServiceUnavailable)
		return
	}
	q.r.Body = http.MaxBytesReader(w, q.r.Body, 64<<10)
	ctx, cancel := context.WithTimeout(q.r.Context(), SetVerifyTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = target.Scheme, target.Host
			pr.Out.URL.Path = strings.TrimRight(target.Path, "/") + "/" + url.PathEscape(p.SiteKey) + "/" + call
			pr.Out.URL.RawPath, pr.Out.URL.RawQuery = "", ""
			pr.Out.Host = target.Host
			for k := range pr.Out.Header {
				if k != "Content-Type" && k != "Accept" && k != "Content-Length" {
					pr.Out.Header.Del(k)
				}
			}
			// Cap rate limits per visitor: it sees the address the gate trusted
			// (pick X-Forwarded-For in Cap's instance settings), not the core's.
			pr.Out.Header.Set("X-Forwarded-For", q.clientIP)
			pr.Out.Header.Set("X-Real-Ip", q.clientIP)
		},
		ModifyResponse: func(res *http.Response) error {
			res.Header.Del("Set-Cookie")
			if res.StatusCode >= 500 {
				s.failed(p, b, fmt.Errorf("the Cap provider answered %s", res.Status))
			} else {
				b.result(true, s.now(), 0, 0)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			s.failed(p, b, err)
			http.Error(w, `{"error":"the challenge provider could not be reached"}`, http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, q.r.WithContext(ctx))
}

// Test checks a provider: Cap is reachable and knows the site key and
// secret. It sends a token that cannot exist: a working Cap answers that the
// token was not found; a wrong key or secret, or no Cap, says so.
func (s *Service) Test(ctx context.Context, p Provider) error {
	if err := p.Validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, SetVerifyTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	body, _ := json.Marshal(map[string]string{"secret": p.Secret, "response": "kild-test:" + randomHex(8)})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.URL, "/")+"/"+url.PathEscape(p.SiteKey)+"/siteverify", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("the Cap provider at %s could not be reached (%v); check that the Cap service runs and that Kild's server can reach this URL", p.URL, err)
	}
	defer func() { _ = res.Body.Close() }()
	var sv siteverifyResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&sv); err != nil {
		return fmt.Errorf("%s answered %s with something that is not Cap's JSON; check that the URL is Cap's base URL (not its dashboard path)", p.URL, res.Status)
	}
	low := strings.ToLower(sv.Error)
	switch {
	case strings.Contains(low, "secret") || strings.Contains(low, "site key") || strings.Contains(low, "sitekey"):
		return fmt.Errorf("the Cap provider does not accept this site key and secret (%s); copy both again from Cap's dashboard, Site keys", sv.Error)
	case res.StatusCode >= 500:
		return fmt.Errorf("the Cap provider answered %s (%s); check its logs", res.Status, sv.Error)
	}
	return nil
}

// ---- circuit breaker ----

// breaker skips Cap after failures in a row, for a cooldown; then one call
// tries again (a failure reopens it at once).
type breaker struct {
	mu        sync.Mutex
	fails     int
	openUntil time.Time
	alerted   bool
}

func (s *Service) breaker(u string) *breaker {
	b, _ := s.breakers.LoadOrStore(u, &breaker{})
	return b.(*breaker)
}

func (b *breaker) ready(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !now.Before(b.openUntil)
}

// result records a call; it reports true when this failure opened the
// breaker for the first time since Cap last answered (alert once).
func (b *breaker) result(ok bool, now time.Time, n int, cooldown time.Duration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok {
		b.fails, b.openUntil, b.alerted = 0, time.Time{}, false
		return false
	}
	b.fails++
	if b.fails < max(n, 1) {
		return false
	}
	b.openUntil = now.Add(cooldown)
	first := !b.alerted
	b.alerted = true
	return first
}

// Open reports whether the breaker for a provider URL is skipping it.
func (s *Service) Open(u string) bool { return !s.breaker(strings.TrimRight(u, "/")).ready(s.now()) }
