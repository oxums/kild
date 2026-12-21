package inspector

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// Signature handling on a replay.
const (
	SigStrip  = "strip"  // default: signature and credential headers are left out
	SigKeep   = "keep"   // sent as recorded (needs the reveal permission)
	SigResign = "resign" // left out, then signed again with the given secret
)

// Resign schemes.
var Schemes = []string{"stripe", "github", "slack", "standard"}

// ReplayTarget is where a replay goes: a service (the recording's own, or
// one of the same name in another environment) or any URL.
type ReplayTarget struct {
	Env, Service string // a service: dialled on its private address
	URL          string // any address: through the outbound guard
	Label        string // shown in the list
}

// ReplayOptions tune one replay.
type ReplayOptions struct {
	Signatures string // SigStrip (""), SigKeep or SigResign
	Scheme     string // SigResign: one of Schemes
	Secret     string // SigResign: the endpoint's signing secret; used once, never stored
	User       string // for the rate limit
}

var (
	// ErrRateLimited: the user sent inspector.replay.per_minute replays in the last minute.
	ErrRateLimited = errors.New("too many replays")
	// ErrLoop: the replay would go past inspector.replay.max_hops.
	ErrLoop = errors.New("replay hop limit reached")
)

// hopByHop are the headers a proxy never forwards (RFC 9110 §7.6.1), with the
// ones the client recomputes.
var hopByHop = []string{"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer",
	"Transfer-Encoding", "Upgrade", "Content-Length", "Host", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip"}

// allowReplay counts one replay against the user's minute.
func (s *Service) allowReplay(user string) error {
	limit := SetReplayRate.Get(s.o.Config, config.Instance)
	now := s.o.Now()
	s.rmu.Lock()
	defer s.rmu.Unlock()
	recent := s.replays[user][:0]
	for _, t := range s.replays[user] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) >= limit {
		s.replays[user] = recent
		wait := time.Minute - now.Sub(recent[0])
		return fmt.Errorf("%w: %d in the last minute, the limit is %d (inspector.replay.per_minute); try again in %d seconds", ErrRateLimited, len(recent), limit, int(wait.Seconds())+1)
	}
	s.replays[user] = append(recent, now)
	return nil
}

// ReplayRequest builds the request a replay of r sends to base (scheme and host).
func (s *Service) ReplayRequest(ctx context.Context, r *Record, base string, o ReplayOptions) (*http.Request, error) {
	if why := r.notReplayable(); why != "" {
		if r.Has(FlagTruncated) {
			return nil, fmt.Errorf("%w (%s)", ErrTruncated, why)
		}
		return nil, errors.New(why)
	}
	maxHops := SetMaxHops.Get(s.o.Config, config.Instance)
	if r.Hops+1 >= maxHops {
		return nil, fmt.Errorf("%w: this request already went through %d replays or forwards and the limit is %d (inspector.replay.max_hops); replay the first recording instead", ErrLoop, r.Hops, maxHops)
	}
	u := strings.TrimRight(base, "/") + r.Path
	if r.Parts.Query != "" {
		u += "?" + r.Parts.Query
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, u, bytes.NewReader(r.Parts.ReqBody))
	if err != nil {
		return nil, fmt.Errorf("build the replay: %w", err)
	}
	req.Header = r.Parts.ReqHeader.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	for _, h := range hopByHop {
		req.Header.Del(h)
	}
	red := RedactionFor(s.o.Config, s.chain(r.Project, r.Env))
	switch o.Signatures {
	case "", SigStrip:
		stripSecrets(req.Header, red)
	case SigKeep:
	case SigResign:
		id := req.Header.Get("Webhook-Id")
		stripSecrets(req.Header, red)
		if err := Resign(req.Header, o.Scheme, o.Secret, id, r.Parts.ReqBody, s.o.Now()); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("signatures: %q is not strip, keep or resign", o.Signatures)
	}
	req.Header.Set(HeaderReplay, strconv.Itoa(r.Hops+1))
	req.Header.Set("X-Kild-Replay-Of", r.ID)
	req.ContentLength = int64(len(r.Parts.ReqBody))
	return req, nil
}

func stripSecrets(h http.Header, red Redaction) {
	for k := range h {
		if red.Headers[http.CanonicalHeaderKey(k)] {
			h.Del(k)
		}
	}
}

// Resign signs a body again for a scheme, with the current time.
func Resign(h http.Header, scheme, secret, msgID string, body []byte, now time.Time) error {
	if secret == "" {
		return errors.New("signing again needs the endpoint's signing secret (secret); find it where the webhook is set up at the provider")
	}
	ts := strconv.FormatInt(now.Unix(), 10)
	switch scheme {
	case "stripe": // Stripe-Signature: t=<ts>,v1=hex(HMAC-SHA256(secret, "<ts>.<body>"))
		h.Set("Stripe-Signature", "t="+ts+",v1="+hmacHex(secret, ts+"."+string(body)))
	case "github": // X-Hub-Signature-256: sha256=hex(HMAC-SHA256(secret, body))
		h.Set("X-Hub-Signature-256", "sha256="+hmacHex(secret, string(body)))
	case "slack": // X-Slack-Signature: v0=hex(HMAC-SHA256(secret, "v0:<ts>:<body>"))
		h.Set("X-Slack-Request-Timestamp", ts)
		h.Set("X-Slack-Signature", "v0="+hmacHex(secret, "v0:"+ts+":"+string(body)))
	case "standard": // Standard Webhooks: the id is kept, the time is now
		if msgID == "" {
			msgID = "msg_" + newRowID(now)
		}
		if err := outbound.SetHeaders(h, msgID, now, body, secret); err != nil {
			return fmt.Errorf("sign with the Standard Webhooks secret: %w (it looks like whsec_ followed by base64)", err)
		}
	default:
		return fmt.Errorf("scheme: %q is not one Kild signs; use one of %s, or keep the original signature", scheme, strings.Join(Schemes, ", "))
	}
	return nil
}

func hmacHex(secret, msg string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

// Replay sends r again to t and records the replay next to it (same list,
// replayOf set). The answer is the replay's recording; its Error says why
// it failed when it did.
func (s *Service) Replay(ctx context.Context, r *Record, t ReplayTarget, o ReplayOptions) (*Record, error) {
	if err := s.allowReplay(o.User); err != nil {
		return nil, err
	}
	base := t.URL
	client := outbound.Client(s.o.Config)
	if t.Service != "" {
		addr, err := s.o.ServiceAddr(ctx, t.Env, t.Service)
		if err != nil {
			return nil, err
		}
		base, client = "http://"+addr, &http.Client{Transport: transport, CheckRedirect: noRedirect}
	}
	if base == "" {
		return nil, errors.New("pick where the replay goes: a service, or a URL")
	}
	timeout := SetForwardTimeout.Get(s.o.Config, config.Instance)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := s.ReplayRequest(ctx, r, base, o)
	if err != nil {
		return nil, err
	}
	if t.Service != "" && r.Parts.Host != "" {
		req.Host = r.Parts.Host // the service sees the host it was called on
	}
	now := s.o.Now()
	rep := &Record{ID: newRowID(now), Project: r.Project, Env: r.Env, Service: r.Service, Source: r.Source, ReplayOf: r.ID, At: now,
		KeepUntil: r.KeepUntil, Method: r.Method, Path: r.Path, ContentType: r.ContentType, Hops: r.Hops + 1, Flags: FlagReplay,
		ReqBytes: int64(len(r.Parts.ReqBody)), ReqSHA256: r.ReqSHA256, Target: t.Label,
		Parts: Parts{Query: r.Parts.Query, Host: req.Host, ReqHeader: req.Header.Clone(), ReqBody: r.Parts.ReqBody}}
	if rep.KeepUntil.Before(now) {
		_, rep.KeepUntil = keep(s.o.Config, s.chain(r.Project, r.Env), 0, 0, now)
	}
	resp, err := client.Do(req)
	rep.Duration = s.o.Now().Sub(now)
	if err != nil {
		rep.Flags |= FlagFailed
		rep.Error = err.Error()
	} else {
		limit := SetBodyMax.Get(s.o.Config, s.chain(r.Project, r.Env))
		body, n := readCapped(resp.Body, limit)
		_ = resp.Body.Close()
		rep.Status, rep.RespBytes = resp.StatusCode, n
		rep.Parts.RespHeader, rep.Parts.RespBody = resp.Header, body
		if n > int64(len(body)) {
			rep.Flags |= FlagRespTruncated
		}
	}
	if err := s.insert(context.WithoutCancel(ctx), r.Project, []*Record{rep}); err != nil {
		s.o.Log.Warn("inspector: the replay was sent but not recorded", "project", r.Project, "err", err)
		rep.Error = strings.TrimSpace(rep.Error + " (sent, but not recorded: " + StoreErrorText(err) + ")")
	} else {
		s.o.Live(r.Env, EventRecorded, ownerOf(rep), rep.Summary())
	}
	return rep, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// readCapped reads all of r, keeping the first max bytes; it answers the kept bytes and the full length.
func readCapped(r io.Reader, max int) ([]byte, int64) {
	var buf bytes.Buffer
	n, _ := io.Copy(&buf, io.LimitReader(r, int64(max)))
	rest, _ := io.Copy(io.Discard, io.LimitReader(r, 64<<20)) // drain (bounded) so the connection is reused, and count
	return buf.Bytes(), n + rest
}
