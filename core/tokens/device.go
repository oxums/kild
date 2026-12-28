package tokens

// Browser sign-in for the CLI: the OAuth 2.0 Device Authorization Grant
// (RFC 8628, decision D178). `kild link` asks for a code (POST /v1/auth/device),
// the person approves it in a signed-in browser (/cli/authorize?code=...), and
// the CLI polls POST /v1/tokens/exchange with the device_code grant until it
// gets a personal token marked source "cli".
//
// Hardening, by source:
//   - user codes: 8 letters from RFC 8628 6.1's BCDFGHJKLMNPQRSTVWXZ (no vowels,
//     so no words; about 34 bits), shown as WDJB-MJHT and compared without case
//     or dashes; wrong codes are rate limited per person (RFC 8628 5.1).
//   - codes for another Kild's page (D377) are 12 digits, the other form of RFC 8628
//     6.1, shown as 482915-073642: six at random, and six that follow from them and
//     from both addresses (PeerCode). That page shows the code the other instance gave
//     it, and one that was taken over could give it the code of a sign-in it started on
//     a third instance: the person would find the same code there, and approve. The home
//     server refuses a code that was not made for its page and the address it asked.
//   - device codes: 256 random bits, stored only as a SHA-256 hash; they work
//     once (RFC 8628 5.2) and polls faster than the interval get slow_down (3.5).
//   - remote phishing (RFC 8628 5.4, the cross-device BCP): the approval page
//     shows who asks (host, OS, version, address, same network or not), needs a
//     signed-in session, and every link lands in the audit log and the inbox
//     (Okta's and Microsoft's advice: monitor device-code grants). auth.cli.enabled
//     turns the flow off.
//   - no secret at rest: the token is minted when the CLI collects it, inside the
//     transaction that marks the request used.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
)

var (
	setCLIEnabled = config.NewBool("auth.cli.enabled", true,
		config.Desc("Browser sign-in for the CLI", "kild link signs the CLI in through a browser: it shows a code, someone signed in approves it at /cli/authorize, and the CLI gets a token. Other Kilds' Instances pages sign in the same way. Off: the CLI signs in with email and password only, and nobody can add an access for another Kild's page."))
	setCLICodeTTL = config.NewDuration("auth.cli.code_ttl", 10*time.Minute,
		config.Desc("CLI sign-in code lifetime", "How long a code from kild link can be approved and collected before the CLI must ask for a new one."),
		config.UnitOf("ms"), config.Range(ms(time.Minute), ms(time.Hour)))
	setCLIPoll = config.NewDuration("auth.cli.poll_interval", 5*time.Second,
		config.Desc("CLI sign-in poll interval", "How often the CLI asks whether its code was approved. Faster polls are answered slow_down and the CLI waits 5 seconds longer (RFC 8628)."),
		config.UnitOf("ms"), config.Range(1000, ms(time.Minute)), config.IsAdvanced())
	setCLILifetime = config.NewDuration("auth.cli.token_lifetime", 90*day,
		config.Desc("CLI token lifetime", "How long a token from kild link lives when the CLI asks for no other lifetime. The CLI renews it while in use. auth.token.max_lifetime still caps it."),
		config.UnitOf("ms"), config.Range(ms(time.Hour), ms(3650*day)))
	setCLICodeLen = config.NewInt("auth.cli.user_code_length", 8, // the codes for another Kild's page always have peerCodeLen digits
		config.Desc("CLI sign-in code length", "Letters in the code people compare between terminal and browser. 8 gives about 34 bits (RFC 8628 6.1)."),
		config.Range(6, 12), config.IsAdvanced())
	setCLIMaxPending = config.NewInt("auth.cli.max_pending_per_address", 5,
		config.Desc("Waiting CLI sign-ins per address", "How many unapproved kild link codes one address (one /64 network for IPv6) may hold at once. More are refused until one is used or expires."),
		config.Range(1, 1000))
	setCLIAttempts = config.NewInt("auth.cli.code_attempts", 10,
		config.Desc("Wrong CLI codes per person", "How many unknown codes one person may look up per auth.cli.code_ttl before lookups are refused (stops guessing, RFC 8628 5.1)."),
		config.Range(1, 10_000), config.IsAdvanced())
	setCLINotify = config.NewBool("auth.cli.notify_on_link", true,
		config.Desc("Notify on new CLI", "Send the person a \"New CLI linked\" notification each time kild link gets a token for their account."))
	setCLIScopes = config.NewString("auth.cli.default_scopes", "",
		config.Desc("CLI token scopes", "Comma-separated scopes for tokens from kild link when the CLI asks for none, e.g. read,deploy. Empty: everything the person may do. The approval page can narrow them."))
)

func init() {
	notify.RegisterEvent(notify.EventType{Name: "token.cli_linked", Group: "Security", Title: "CLI linked",
		Description: "kild link signed a CLI in to your account through the browser.", Severity: notify.Info})
}

// RFC 8628 identifiers and Kild's record kind.
const (
	GrantDeviceCode = "urn:ietf:params:oauth:grant-type:device_code"
	KindDevice      = "auth.device" // ID: the user code without its dash
	SourceCLI       = "cli"
	userCodeLetters = "BCDFGHJKLMNPQRSTVWXZ" // RFC 8628 6.1
	userCodeDigits  = "0123456789"           // for another Kild's page
	peerCodeLen     = 12
	deviceCodePre   = "kdc_"
)

// Device request states.
const (
	DevicePending  = "pending"
	DeviceApproved = "approved"
	DeviceDenied   = "denied"
	DeviceLinked   = "linked"
	DeviceExpired  = "expired"
)

// DeviceStart is a device authorization request (RFC 8628 3.1) with the
// facts the approval page shows.
type DeviceStart struct {
	ClientID    string `json:"client_id,omitempty" doc:"Optional; kild-cli by default."`
	ClientName  string `json:"client_name,omitempty" doc:"Shown on the approval page, e.g. kild CLI."`
	Hostname    string `json:"hostname,omitempty" doc:"The machine's name; the token is called \"kild CLI on <hostname>\"."`
	OS          string `json:"os,omitempty" doc:"GOOS: linux, windows, darwin."`
	Arch        string `json:"arch,omitempty" doc:"GOARCH: amd64, arm64."`
	Version     string `json:"version,omitempty" doc:"The client's version."`
	Scope       string `json:"scope,omitempty" doc:"Space-separated scopes (read, deploy, environment:edit, ...). Empty: auth.cli.default_scopes."`
	Lifetime    int64  `json:"lifetime,omitempty" doc:"Seconds the token should live. 0: auth.cli.token_lifetime; capped by auth.token.max_lifetime."`
	PeerOrigin  string `json:"peer_origin,omitempty" doc:"Another Kild that adds this one to its Instances page: the address of that page, like https://kild.example.com. The token then reaches only what that page needs, and pages of that address may read it from the browser."`
	PeerAddress string `json:"peer_address,omitempty" doc:"With peer_origin: the address that page's server asks this Kild at. The code is made for the two addresses, and it can be allowed only at this one."`
	IP          string `json:"-"`
	UserAgent   string `json:"-"`
}

// DeviceGrant is the device authorization response (RFC 8628 3.2) without
// the URIs, which the API builds from the instance's address.
type DeviceGrant struct {
	DeviceCode string
	UserCode   string // display form, WDJB-MJHT
	ExpiresIn  int
	Interval   int
}

// deviceRec is the stored request (record kind auth.device, scope "address").
type deviceRec struct {
	Hash       string     `json:"hash"` // SHA-256 of the device code
	ClientID   string     `json:"clientId"`
	Client     string     `json:"client"`
	Hostname   string     `json:"hostname"`
	OS         string     `json:"os"`
	Arch       string     `json:"arch"`
	Version    string     `json:"version"`
	IP         string     `json:"ip"`
	UserAgent  string     `json:"userAgent"`
	Scopes     []string   `json:"scopes"`
	Lifetime   int64      `json:"lifetime"` // seconds
	State      string     `json:"state"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	Name       string     `json:"name,omitempty"`
	ApprovedBy string     `json:"approvedBy,omitempty"`
	DecidedAt  *time.Time `json:"decidedAt,omitempty"`
	TokenID    string     `json:"tokenId,omitempty"`
	Origin     string     `json:"origin,omitempty"`  // of a peer (D377)
	Address    string     `json:"address,omitempty"` // it asked at
	Via        string     `json:"via,omitempty"`     // domain.SSOMain: approved in a session that came through the main instance
}

// DeviceView is a request as the approval page shows it.
type DeviceView struct {
	UserCode           string    `json:"userCode" doc:"Display form: letters for a CLI (WDJB-MJHT), digits for another Kild's page (482915-073642)."`
	State              string    `json:"state" enum:"pending,approved,denied,linked,expired"`
	ClientName         string    `json:"clientName"`
	Hostname           string    `json:"hostname"`
	OS                 string    `json:"os"`
	Arch               string    `json:"arch"`
	Version            string    `json:"version"`
	Address            string    `json:"address" doc:"The address that started kild link."`
	Network            string    `json:"network" enum:"same_address,same_network,different_network" doc:"That address compared with the caller's (same /24 for IPv4, /64 for IPv6)."`
	Scopes             []string  `json:"scopes" doc:"Requested scopes; empty: everything the person may do."`
	LifetimeSeconds    int64     `json:"lifetimeSeconds" doc:"How long the token will live."`
	MaxLifetimeSeconds int64     `json:"maxLifetimeSeconds" doc:"auth.token.max_lifetime."`
	TokenName          string    `json:"tokenName" doc:"The token's name: kild CLI on <hostname> unless the approver renamed it."`
	CreatedAt          time.Time `json:"createdAt"`
	ExpiresAt          time.Time `json:"expiresAt" doc:"When the code stops working."`
	TokenID            string    `json:"tokenId,omitempty" doc:"Set once the CLI collected its token."`
	ApprovedBy         string    `json:"approvedBy,omitempty" doc:"The user who approved or denied it."`
	PeerOrigin         string    `json:"peerOrigin,omitempty" doc:"Set when another Kild asks, for its Instances page: the address it says it has, which anybody can say. The approval page asks that address itself (GET <peerOrigin>/v1/peers/asked) and allows nothing when it says no."`
	PeerAddress        string    `json:"peerAddress,omitempty" doc:"With peerOrigin: the address of the Kild it asked. When the approval page is open at another address, somebody passed the sign-in on to here, and the page allows nothing."`
}

// ApproveInput narrows what the approver grants. Zero values keep the request's.
type ApproveInput struct {
	Name            string   `json:"name,omitempty" maxLength:"200" doc:"Token name. Empty: kild CLI on <hostname>."`
	Scopes          []string `json:"scopes,omitempty" doc:"Scopes for the token. Omitted: the requested ones."`
	LifetimeSeconds int64    `json:"lifetimeSeconds,omitempty" minimum:"0" doc:"Token lifetime. 0: the requested one; capped by auth.token.max_lifetime."`
}

// DeviceError is an approval-page error that explains itself (RFC 9457 in the API).
type DeviceError struct {
	Status     int
	Code       string
	Title      string
	Detail     string
	RetryAfter time.Duration
}

func (e *DeviceError) Error() string { return e.Title + ": " + e.Detail }

// Problem is the API's self-explaining error hook.
func (e *DeviceError) Problem() (int, string, string, string) {
	return e.Status, e.Code, e.Title, e.Detail
}

func deviceDisabled() *ExchangeError {
	return xerr(http.StatusForbidden, "unauthorized_client", "Browser sign-in for the CLI is turned off",
		"An admin turned off auth.cli.enabled on this instance.", "sign in with email and password instead, or ask an admin to turn on Settings › auth.cli.enabled.")
}

// ---- start (public) ----

// CodeLength is how many letters a code of kild link has; the page where it is typed counts them.
func (s *Service) CodeLength() int { return setCLICodeLen.Get(s.cfg, config.Instance) }

// StartDevice opens a device request. Errors are *ExchangeError (RFC 6749 5.2).
func (s *Service) StartDevice(ctx context.Context, in DeviceStart) (*DeviceGrant, error) {
	ctx = store.WithActor(ctx, "system")
	if !setCLIEnabled.Get(s.cfg, config.Instance) {
		if in.PeerOrigin != "" { // read on that Kild's page
			return nil, xerr(http.StatusForbidden, "unauthorized_client", "It takes no sign-ins from other pages", "An admin there turned off auth.cli.enabled, which other Kilds' pages and the CLI both sign in with.",
				"ask an admin there to turn it on: kild config set auth.cli.enabled true")
		}
		return nil, deviceDisabled()
	}
	scopes, err := NormalizeScopes(strings.Fields(in.Scope))
	if err != nil {
		return nil, xerr(400, "invalid_scope", "The requested scope is not valid", err.Error(), "send scopes such as read, deploy or environment:edit, separated by spaces, or none for everything.")
	}
	if strings.TrimSpace(in.Scope) == "" {
		if scopes, err = NormalizeScopes(strings.Split(setCLIScopes.Get(s.cfg, config.Instance), ",")); err != nil {
			return nil, xerr(500, "server_error", "auth.cli.default_scopes is not valid", err.Error(), "an admin fixes auth.cli.default_scopes in Settings.")
		}
	}
	origin, address := "", ""
	if in.PeerOrigin != "" {
		if origin, address = PeerOrigin(in.PeerOrigin), PeerOrigin(in.PeerAddress); origin == "" || address == "" {
			return nil, xerr(400, "invalid_request", "peer_origin or peer_address is not an address", "They are the address of the other Kild's dashboard and the one it asks this Kild at, both without a path.", "send them like https://kild.example.com.")
		}
		bad := notForPeers(scopes)
		scopes = slices.DeleteFunc(scopes, func(v string) bool { return v == AskUpdate })
		if bad != "" || len(scopes) == 0 {
			return nil, xerr(400, "invalid_scope", "Another Kild may not ask for this", fmt.Sprintf("It asked for %q; an Instances page gets at most %s.", in.Scope, strings.Join(PeerScopes, ", ")), "ask for some of these.")
		}
	}
	if in.Lifetime < 0 {
		return nil, xerr(400, "invalid_request", "lifetime is negative", "It is a number of seconds.", "send a positive number of seconds, or none for the default.")
	}
	life := s.cliLifetime(time.Duration(in.Lifetime) * time.Second)

	now, ttl := s.now(), setCLICodeTTL.Get(s.cfg, config.Instance)
	if wait, err := s.pendingWait(ctx, caller(in.IP), now); err != nil {
		return nil, err
	} else if wait > 0 {
		e := xerr(http.StatusTooManyRequests, "slow_down", "Too many sign-in codes waiting",
			fmt.Sprintf("This address holds %d codes nobody approved yet (auth.cli.max_pending_per_address).", setCLIMaxPending.Get(s.cfg, config.Instance)),
			fmt.Sprintf("approve or deny one in the browser, or wait %s for the oldest to expire.", wait.Round(time.Second)))
		e.RetryAfter = wait
		return nil, e
	}
	rec := deviceRec{ClientID: clip(in.ClientID, 64, "kild-cli"), Client: clip(in.ClientName, 64, "kild CLI"), Hostname: clip(in.Hostname, 253, "unknown host"),
		OS: clip(in.OS, 32, ""), Arch: clip(in.Arch, 32, ""), Version: clip(in.Version, 64, ""), IP: in.IP, UserAgent: clip(in.UserAgent, 256, ""),
		Scopes: scopes, Lifetime: int64(life / time.Second), State: DevicePending, ExpiresAt: now.Add(ttl), Origin: origin, Address: address}
	if rec.Scopes == nil {
		rec.Scopes = []string{}
	}
	for range 5 { // 20^8 codes: a clash is rare, five in a row is a broken random source
		code := newUserCode(setCLICodeLen.Get(s.cfg, config.Instance), userCodeLetters)
		if origin != "" {
			code = NormalizeCode(PeerCode(newUserCode(peerCodeLen/2, userCodeDigits), origin, address))
		}
		if _, err := s.st.GetRecord(ctx, KindDevice, code); err == nil {
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		secret := make([]byte, 32)
		_, _ = rand.Read(secret)
		device := deviceCodePre + code + "_" + base64.RawURLEncoding.EncodeToString(secret)
		rec.Hash = domain.HashSecret(device)
		data, _ := json.Marshal(rec)
		if err := s.st.PutRecord(ctx, &store.Record{Kind: KindDevice, ID: code, Scope: "address", ScopeID: caller(in.IP), Data: data}); err != nil {
			return nil, err
		}
		return &DeviceGrant{DeviceCode: device, UserCode: DisplayCode(code), ExpiresIn: int(ttl / time.Second),
			Interval: max(1, int(setCLIPoll.Get(s.cfg, config.Instance)/time.Second))}, nil
	}
	return nil, errors.New("no free user code after 5 tries")
}

// cliLifetime is the requested lifetime (0: auth.cli.token_lifetime) capped by auth.token.max_lifetime.
func (s *Service) cliLifetime(want time.Duration) time.Duration {
	if want <= 0 {
		want = setCLILifetime.Get(s.cfg, config.Instance)
	}
	return max(time.Minute, min(want, s.auth.TokenMaxLifetime()))
}

// caller is what the limit of waiting codes counts: an address, and for IPv6 its /64, which one machine has all of.
func caller(ip string) string {
	if a, err := netip.ParseAddr(ip); err == nil && a.Unmap().Is6() {
		return netip.PrefixFrom(a, 64).Masked().String()
	}
	return ip
}

// pendingWait: how long until this caller may start another request (0: now).
func (s *Service) pendingWait(ctx context.Context, from string, now time.Time) (time.Duration, error) {
	list, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: KindDevice, Scope: "address", ScopeIDs: []string{from}}, store.Page{Limit: 1000})
	if err != nil {
		return 0, err
	}
	n, first := 0, time.Time{}
	for _, r := range list.Items {
		var d deviceRec
		if json.Unmarshal(r.Data, &d) != nil || d.State != DevicePending || !d.ExpiresAt.After(now) {
			continue
		}
		n++
		if first.IsZero() || d.ExpiresAt.Before(first) {
			first = d.ExpiresAt
		}
	}
	if n < setCLIMaxPending.Get(s.cfg, config.Instance) {
		return 0, nil
	}
	return first.Sub(now), nil
}

func clip(v string, n int, def string) string {
	// One line on the approval page and in the message, without characters that turn or hide the rest.
	v = strings.Join(strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == utf8.RuneError || !unicode.IsPrint(r) }), " ")
	if v == "" {
		return def
	}
	if len(v) > n {
		v = strings.ToValidUTF8(v[:n], "")
	}
	return v
}

func newUserCode(n int, alphabet string) string {
	b := make([]byte, 0, n)
	buf := make([]byte, 1)
	for len(b) < n {
		_, _ = rand.Read(buf)
		if int(buf[0]) < 256-256%len(alphabet) { // rejection keeps every letter equally likely
			b = append(b, alphabet[int(buf[0])%len(alphabet)])
		}
	}
	return string(b)
}

// NormalizeCode turns what someone typed (wdjb-mjht, "WDJB MJHT", 482915 073642) into the stored form.
func NormalizeCode(v string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(v) {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func validCode(c string) bool {
	return len(c) >= 6 && len(c) <= 12 && strings.Trim(c, userCodeLetters) == "" || len(c) == peerCodeLen && strings.Trim(c, userCodeDigits) == ""
}

// DisplayCode splits a code in two groups: WDJBMJHT → WDJB-MJHT.
func DisplayCode(c string) string {
	h := (len(c) + 1) / 2
	return c[:h] + "-" + c[h:]
}

// ---- the approval page (signed-in sessions) ----

func sessionOnly(p *auth.Principal) error {
	if p == nil || p.User == nil {
		return auth.ErrUnauthenticated
	}
	if p.Token != nil || p.Session == nil {
		return fmt.Errorf("%w: approving a CLI sign-in needs a signed-in browser session, not an API token; open the link kild link printed in your browser", authz.ErrForbidden)
	}
	return nil
}

// lookup finds a request by user code, counting unknown codes against the person.
func (s *Service) lookup(ctx context.Context, p *auth.Principal, code string) (*store.Record, *deviceRec, error) {
	if err := sessionOnly(p); err != nil {
		return nil, nil, err
	}
	if !setCLIEnabled.Get(s.cfg, config.Instance) {
		return nil, nil, &DeviceError{Status: 403, Code: "cli_signin_off", Title: "Browser sign-in for the CLI is turned off",
			Detail: "An admin turned off auth.cli.enabled. Sign the CLI in with email and password, or ask an admin to turn auth.cli.enabled back on in Settings."}
	}
	if wait := s.codeLimited(p.User.ID, false); wait > 0 {
		return nil, nil, &DeviceError{Status: 429, Code: "rate_limited", Title: "Too many wrong codes", RetryAfter: wait,
			Detail: fmt.Sprintf("You looked up %d unknown codes recently (auth.cli.code_attempts). Wait %s, then copy the code exactly.", setCLIAttempts.Get(s.cfg, config.Instance), wait.Round(time.Second))}
	}
	c := NormalizeCode(code)
	var r *store.Record
	var err error
	if validCode(c) {
		r, err = s.st.GetRecord(ctx, KindDevice, c)
	} else {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		s.codeLimited(p.User.ID, true)
		return nil, nil, &DeviceError{Status: 404, Code: "not_found", Title: "No sign-in waits for this code",
			Detail: "The code is wrong, or it expired and was cleaned up. Compare it with where you got it, or get a new one there: kild link in a terminal, or Sign in on another Kild's Instances page."}
	}
	if err != nil {
		return nil, nil, err
	}
	var d deviceRec
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return nil, nil, fmt.Errorf("device request %s: %w", r.ID, err)
	}
	return r, &d, nil
}

// codeLimited counts a wrong code (miss) and says how long the person must wait (0: fine).
func (s *Service) codeLimited(userID string, miss bool) time.Duration {
	max, win := setCLIAttempts.Get(s.cfg, config.Instance), setCLICodeTTL.Get(s.cfg, config.Instance)
	now := s.now()
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	if s.codeMisses == nil {
		s.codeMisses = map[string]*window{}
	}
	w := s.codeMisses[userID]
	if w == nil || now.Sub(w.start) >= win {
		if !miss {
			return 0
		}
		w = &window{start: now}
		s.codeMisses[userID] = w
	}
	if miss {
		w.n++
	}
	if w.n >= max {
		return w.start.Add(win).Sub(now)
	}
	return 0
}

func (s *Service) view(r *store.Record, d *deviceRec, browserIP string) *DeviceView {
	state := d.State
	if (state == DevicePending || state == DeviceApproved) && !d.ExpiresAt.After(s.now()) {
		state = DeviceExpired
	}
	scopes := d.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	return &DeviceView{UserCode: DisplayCode(r.ID), State: state, ClientName: d.Client, Hostname: d.Hostname, OS: d.OS, Arch: d.Arch,
		Version: d.Version, Address: d.IP, Network: Network(d.IP, browserIP), Scopes: scopes, LifetimeSeconds: d.Lifetime,
		MaxLifetimeSeconds: int64(s.auth.TokenMaxLifetime() / time.Second), TokenName: cliName(d),
		CreatedAt: r.CreatedAt, ExpiresAt: d.ExpiresAt, TokenID: d.TokenID, ApprovedBy: d.ApprovedBy, PeerOrigin: d.Origin, PeerAddress: d.Address}
}

func cliName(d *deviceRec) string {
	if d.Name != "" {
		return d.Name
	}
	if d.Origin != "" {
		_, host, _ := strings.Cut(d.Origin, "://")
		return "Instances page of " + host
	}
	return d.Client + " on " + d.Hostname
}

// Network compares two addresses: same_address, same_network (IPv4 /24, IPv6 /64) or different_network.
func Network(a, b string) string {
	x, y := net.ParseIP(a), net.ParseIP(b)
	switch {
	case x == nil || y == nil:
		return "different_network"
	case x.Equal(y), x.IsLoopback() && y.IsLoopback():
		return "same_address"
	}
	bits, size := 24, 32
	if x.To4() == nil || y.To4() == nil {
		bits, size = 64, 128
	}
	m := net.CIDRMask(bits, size)
	if x.Mask(m).Equal(y.Mask(m)) {
		return "same_network"
	}
	return "different_network"
}

// GetDevice shows a request to a signed-in person (GET /v1/auth/device/{code}).
func (s *Service) GetDevice(ctx context.Context, p *auth.Principal, code, browserIP string) (*DeviceView, error) {
	r, d, err := s.lookup(ctx, p, code)
	if err != nil {
		return nil, err
	}
	return s.view(r, d, browserIP), nil
}

// ApproveDevice lets the CLI collect a token for p (it is minted at collection).
func (s *Service) ApproveDevice(ctx context.Context, p *auth.Principal, code, browserIP string, in ApproveInput) (*DeviceView, error) {
	return s.decide(ctx, p, code, browserIP, &in)
}

// DenyDevice refuses a request; the CLI gets access_denied.
func (s *Service) DenyDevice(ctx context.Context, p *auth.Principal, code, browserIP string) (*DeviceView, error) {
	return s.decide(ctx, p, code, browserIP, nil)
}

func (s *Service) decide(ctx context.Context, p *auth.Principal, code, browserIP string, approve *ApproveInput) (*DeviceView, error) {
	found, _, err := s.lookup(ctx, p, code)
	if err != nil {
		return nil, err
	}
	var name string
	var scopes []string
	if approve != nil {
		if name = strings.TrimSpace(approve.Name); len(name) > 200 {
			return nil, fmt.Errorf("%w: a token name has at most 200 characters", store.ErrInvalid)
		}
		if approve.Scopes != nil {
			if scopes, err = NormalizeScopes(approve.Scopes); err != nil {
				return nil, err
			}
			if scopes == nil {
				scopes = []string{}
			}
		}
		if approve.LifetimeSeconds < 0 {
			return nil, fmt.Errorf("%w: lifetimeSeconds must be 0 (keep the requested lifetime) or more", store.ErrInvalid)
		}
	}
	var out *DeviceView
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		r, err := tx.GetRecord(ctx, KindDevice, found.ID) // re-read: two tabs may decide at once
		if err != nil {
			return err
		}
		var d deviceRec
		if err := json.Unmarshal(r.Data, &d); err != nil {
			return err
		}
		now := s.now()
		if v := s.view(r, &d, browserIP); v.State != DevicePending {
			return &DeviceError{Status: 409, Code: "not_pending", Title: "This sign-in was already " + v.State,
				Detail: decidedDetail(v.State)}
		}
		d.ApprovedBy, d.DecidedAt = p.User.ID, &now
		action := "auth.cli.denied"
		d.State = DeviceDenied
		if approve != nil {
			action, d.State, d.Name = "auth.cli.approved", DeviceApproved, name
			if p.ThroughMain() {
				d.Via = domain.SSOMain
			}
			if bad := notForPeers(scopes); d.Origin != "" && scopes != nil && (bad != "" || len(scopes) == 0) {
				return fmt.Errorf("%w: another Kild's Instances page gets at least one of %s, and nothing else", store.ErrInvalid, strings.Join(PeerScopes, ", "))
			}
			if scopes != nil {
				d.Scopes = scopes
			}
			if approve.LifetimeSeconds > 0 {
				d.Lifetime = int64(s.cliLifetime(time.Duration(approve.LifetimeSeconds)*time.Second) / time.Second)
			}
		}
		r.Data, _ = json.Marshal(d)
		if err := tx.PutRecord(ctx, r); err != nil {
			return err
		}
		out = s.view(r, &d, browserIP)
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: action, TargetKind: "cli_signin", TargetID: r.ID, TargetName: cliName(&d), Meta: deviceMeta(&d)})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func decidedDetail(state string) string {
	switch state {
	case DeviceApproved:
		return "It was approved; the CLI collects its token on its next poll. Nothing more to do here."
	case DeviceLinked:
		return "The CLI already got its token. Manage it in Settings › API tokens › Linked CLIs."
	case DeviceDenied:
		return "It was denied, so nothing was linked. Run kild link again if you want to sign in."
	}
	return "The code expired before anyone approved it. Run kild link again for a new code."
}

func deviceMeta(d *deviceRec) map[string]any {
	return map[string]any{"client": d.Client, "hostname": d.Hostname, "os": d.OS, "arch": d.Arch, "version": d.Version,
		"address": d.IP, "scopes": d.Scopes, "lifetimeSeconds": d.Lifetime, "peerOrigin": d.Origin}
}

// ---- polling (POST /v1/tokens/exchange, grant device_code) ----

type pollState struct {
	last     time.Time
	interval time.Duration
}

// pollDevice answers one poll (RFC 8628 3.4, 3.5): authorization_pending,
// slow_down, access_denied, expired_token, or the token, minted now.
func (s *Service) pollDevice(ctx context.Context, req ExchangeRequest) (*ExchangeResult, error) {
	if !setCLIEnabled.Get(s.cfg, config.Instance) {
		return nil, deviceDisabled()
	}
	raw := strings.TrimSpace(req.DeviceCode)
	if raw == "" {
		return nil, xerr(400, "invalid_request", "device_code is missing", "The device_code grant needs the device_code from POST /v1/auth/device.", "send device_code=<the code you got>.")
	}
	unknown := xerr(400, "invalid_grant", "Unknown device_code", "It was never issued, or it expired and was cleaned up.", "start again: run kild link (or POST /v1/auth/device).")
	rest, ok := strings.CutPrefix(raw, deviceCodePre)
	code, _, ok2 := strings.Cut(rest, "_")
	if !ok || !ok2 || !validCode(code) {
		return nil, unknown
	}
	r, err := s.st.GetRecord(ctx, KindDevice, code)
	if errors.Is(err, store.ErrNotFound) {
		return nil, unknown
	} else if err != nil {
		return nil, err
	}
	var d deviceRec
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(d.Hash), []byte(domain.HashSecret(raw))) != 1 {
		return nil, unknown
	}
	now := s.now()
	if d.State == DeviceLinked {
		return nil, xerr(400, "invalid_grant", "This device_code was already used", "A device code gives one token (RFC 8628 5.2).", "run kild link again to link another time.")
	}
	if d.State == DeviceDenied {
		s.forgetPoll(code)
		return nil, xerr(400, "access_denied", "The sign-in was denied in the browser", "Someone signed in to Kild chose Deny for this code.", "run kild link again if you meant to sign in, and approve the new code.")
	}
	if !d.ExpiresAt.After(now) {
		s.forgetPoll(code)
		return nil, xerr(400, "expired_token", "The code expired", fmt.Sprintf("Nobody approved it within %s (auth.cli.code_ttl).", human(setCLICodeTTL.Get(s.cfg, config.Instance))), "run kild link again for a new code.")
	}
	if wait := s.tooFast(code, now); wait > 0 {
		e := xerr(400, "slow_down", "Polling too fast", "Polls must be at least the interval apart (RFC 8628 3.5).", fmt.Sprintf("wait %s between polls.", wait.Round(time.Second)))
		return nil, e
	}
	if d.State == DevicePending {
		return nil, xerr(400, "authorization_pending", "Waiting for approval", "Nobody approved the code in the browser yet.", "open the link kild link printed, check the code and approve; keep polling at the interval.")
	}
	return s.mintCLI(ctx, r.ID, req)
}

// tooFast records a poll and returns the new interval when it came early (0: fine).
func (s *Service) tooFast(code string, now time.Time) time.Duration {
	base := setCLIPoll.Get(s.cfg, config.Instance)
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	if s.polls == nil {
		s.polls = map[string]*pollState{}
	}
	if len(s.polls) > 10_000 { // forget abandoned requests so the map stays small
		for k, p := range s.polls {
			if now.Sub(p.last) > setCLICodeTTL.Get(s.cfg, config.Instance) {
				delete(s.polls, k)
			}
		}
	}
	p := s.polls[code]
	if p == nil {
		s.polls[code] = &pollState{last: now, interval: base}
		return 0
	}
	early := now.Sub(p.last) < p.interval*3/4 // a quarter of slack for network jitter
	p.last = now
	if early {
		p.interval += 5 * time.Second // RFC 8628 3.5: the client adds 5 seconds too
		return p.interval
	}
	return 0
}

func (s *Service) forgetPoll(code string) {
	s.rateMu.Lock()
	delete(s.polls, code)
	s.rateMu.Unlock()
}

// mintCLI creates the personal token for an approved request, marks the
// request used and records the link, all in one transaction (so a code gives
// at most one token), then tells the person.
func (s *Service) mintCLI(ctx context.Context, code string, req ExchangeRequest) (*ExchangeResult, error) {
	var res *ExchangeResult
	var d deviceRec
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		r, err := tx.GetRecord(ctx, KindDevice, code)
		if errors.Is(err, store.ErrNotFound) { // CutOff was quicker
			return xerr(400, "access_denied", "The sign-in was called off", "An admin cut this address off after the code was approved.", "ask an admin there, then sign in again.")
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(r.Data, &d); err != nil {
			return err
		}
		again := "run kild link again"
		if d.Origin != "" {
			again = "sign in again"
		}
		if d.State != DeviceApproved {
			return xerr(400, "invalid_grant", "This device_code was already used", "A device code gives one token (RFC 8628 5.2).", again+" to link another time.")
		}
		u, err := tx.GetUser(ctx, d.ApprovedBy)
		if err != nil || u.DisabledAt != nil {
			return xerr(400, "access_denied", "The approving account can't sign in", "The person who approved the code was disabled or deleted since.", "ask an admin there about the account, then "+again+".")
		}
		if err := s.checkCount(ctx, u.ID); err != nil {
			return xerr(400, "access_denied", "Too many tokens", err.Error(), "revoke unused tokens there in Settings › API tokens, then "+again+".")
		}
		now := s.now()
		secret, hash := domain.NewSecret(domain.TokenPersonal)
		dev := &domain.TokenDevice{Client: d.Client, Hostname: d.Hostname, OS: d.OS, Arch: d.Arch, Version: d.Version, IP: d.IP, Origin: d.Origin, Since: now, Via: d.Via}
		source, life := SourceCLI, s.cliLifetime(time.Duration(d.Lifetime)*time.Second)
		if d.Origin != "" {
			source, life = domain.SourcePeer, min(life, setPeerMaxAge.Get(s.cfg, config.Instance))
		}
		t := &domain.Token{Type: domain.TokenPersonal, Name: cliName(&d), UserID: u.ID, Scopes: d.Scopes, Hash: hash, Hint: domain.SecretHint(secret),
			ExpiresAt: now.Add(life), Source: source, Device: dev}
		if err := tx.CreateToken(ctx, t); err != nil {
			return err
		}
		if err := putPeerLink(ctx, tx, t); err != nil {
			return err
		}
		d.State, d.TokenID = DeviceLinked, t.ID
		r.Data, _ = json.Marshal(d)
		if err := tx.PutRecord(ctx, r); err != nil {
			return err
		}
		actx := audit.WithClient(ctx, req.IP, d.UserAgent, u.Name, "")
		if d.Via == domain.SSOMain {
			actx = audit.ThroughMain(actx)
		}
		if err := audit.RecordWith(actx, s.cfg, tx, audit.Entry{Action: "auth.cli.linked", TargetKind: "token", TargetID: t.ID, TargetName: t.Name,
			ActorID: u.ID, Meta: deviceMeta(&d)}); err != nil {
			return err
		}
		res = &ExchangeResult{Token: t, Secret: secret, User: u}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.forgetPoll(code)
	if s.notify != nil && setCLINotify.Get(s.cfg, config.Instance) {
		t := res.Token
		n := notify.Notification{Event: "token.cli_linked", Severity: notify.Info,
			Title: fmt.Sprintf("New CLI linked from %s", d.IP),
			Body: fmt.Sprintf("%s %s on %s (%s/%s) signed in as you from %s and got the token “%s”, which expires %s.\n"+
				"Not you? Revoke it now in Settings › API tokens › Linked CLIs, or: kild tokens revoke %s",
				d.Client, d.Version, d.Hostname, d.OS, d.Arch, d.IP, t.Name, t.ExpiresAt.UTC().Format("2006-01-02"), t.ID),
			Link: "/tokens", ResourceID: t.ID, UserIDs: []string{res.User.ID},
			Fields:   map[string]string{"Device": d.Hostname, "Address": d.IP, "Client": strings.TrimSpace(d.Client + " " + d.Version), "Expires": t.ExpiresAt.UTC().Format(time.RFC3339)},
			DedupKey: "token.cli_linked:" + t.ID}
		if d.Origin != "" {
			n.Title = "The Kild at " + d.Origin + " can see this one"
			n.Body = fmt.Sprintf("You allowed its Instances page to use this Kild as you (%s), until %s. The request came from %s.\n"+
				"Not you? Revoke it now in Settings › API tokens, or: kild tokens revoke %s", strings.Join(t.Scopes, ", "), t.ExpiresAt.UTC().Format("2006-01-02"), d.IP, t.ID)
		}
		if err := s.notify.Send(ctx, n); err != nil {
			s.log.Warn("send token.cli_linked", "token", t.ID, "err", err)
		}
	}
	return res, nil
}

// pruneDevices drops requests a code lifetime after they expired.
func (s *Service) pruneDevices(ctx context.Context, now time.Time) {
	if _, err := s.st.PruneRecords(ctx, KindDevice, now.Add(-2*setCLICodeTTL.Get(s.cfg, config.Instance))); err != nil {
		s.log.Warn("prune device requests", "err", err)
	}
}

// ---- renaming ----

// Rename changes one of p's token names (any principal may rename its own
// token; renaming others needs a session or an all-scope personal token).
func (s *Service) Rename(ctx context.Context, p *auth.Principal, id, name string) (*domain.Token, error) {
	if p == nil || p.User == nil {
		return nil, auth.ErrUnauthenticated
	}
	if p.Token == nil || p.Token.ID != id {
		if err := CanMint(p, time.Time{}); err != nil {
			return nil, err
		}
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 {
		return nil, fmt.Errorf("%w: a token name has 1 to 200 characters", store.ErrInvalid)
	}
	t, err := s.owned(ctx, p.User.ID, id)
	if err != nil {
		return nil, err
	}
	if err := s.st.RenameToken(ctx, t.ID, name); err != nil {
		return nil, err
	}
	t.Name = name
	return t, nil
}
