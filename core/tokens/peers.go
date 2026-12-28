package tokens

// Tokens another Kild gets for its Instances page (D377), through the same
// browser sign-in as the CLI. core/auth confines them to a few routes; the
// addresses here are the pages whose browsers may read those (core/api/cors.go).

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/idna"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// KindPeerLink: another Kild that may use this one. ID: the token's id; scope user.
const KindPeerLink = "peer.link"

// PeerScopes is all that another Kild's Instances page can be given: see the
// state, see names and alerts, install updates (only when the person ticks it).
var PeerScopes = []string{"instance:read", "project:read", "instance:update"}

// AskUpdate is the one of them nobody may ask for: the person adds it, or it is not given.
const AskUpdate = "instance:update"

var setPeerMaxAge = config.NewDuration("peers.token.max_age", 365*24*time.Hour, config.GroupOf("Instances"),
	config.Desc("Access of other Kilds ends after", "How long another Kild's Instances page can keep renewing the access somebody gave it here, counted from the sign-in. After that the person signs in there again, so an access that was stolen does not live for ever."),
	config.UnitOf("ms"), config.Range(86_400_000, 3650*86_400_000))

// notForPeers is the first scope that another Kild may not have.
func notForPeers(scopes []string) string {
	for _, s := range scopes {
		if !slices.Contains(PeerScopes, s) {
			return s
		}
	}
	return ""
}

var reOriginHost = regexp.MustCompile(`^[a-z0-9._:\[\]-]{1,260}$`)

// PeerOrigin is raw as a browser writes it in an Origin header, or "" when it is not one. A name with
// other letters gets its xn-- form, so on the approval page it cannot pass for a similar one.
func PeerOrigin(raw string) string {
	u, err := url.Parse(strings.ToLower(strings.TrimSpace(raw)))
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Hostname() == "" || u.User != nil ||
		u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	host, name := u.Host, u.Hostname()
	if ip, err := netip.ParseAddr(name); err == nil {
		host = strings.Replace(host, name, ip.String(), 1)
	} else if ascii, err := idna.Lookup.ToASCII(name); err == nil && !reOriginHost.MatchString(host) {
		host = strings.Replace(host, name, ascii, 1)
	}
	if !reOriginHost.MatchString(host) {
		return ""
	}
	if u.Scheme == "https" {
		host = strings.TrimSuffix(host, ":443")
	} else {
		host = strings.TrimSuffix(host, ":80")
	}
	return u.Scheme + "://" + host
}

// PeerCode is the code, as it is shown, of a sign-in of the page at origin to the Kild its server asked
// at address: six digits at random, and six that follow from them and from both addresses.
func PeerCode(random, origin, address string) string {
	sum := sha256.Sum256([]byte(random + "\n" + origin + "\n" + address))
	return fmt.Sprintf("%s-%06d", random, binary.BigEndian.Uint64(sum[:])%1_000_000)
}

var rePeerCode = regexp.MustCompile(`^[0-9]{6}-[0-9]{6}$`)

// IsPeerCode says whether a code was made for these two addresses. An instance that was taken over cannot
// pass on the one of a sign-in it started elsewhere: of a million that it starts, one fits.
func IsPeerCode(shown, origin, address string) bool {
	return rePeerCode.MatchString(shown) && shown == PeerCode(shown[:6], origin, address)
}

type peerLink struct {
	Origin string `json:"origin"`
}

// putPeerLink notes which page t is for, when it is another Kild's.
func putPeerLink(ctx context.Context, st interface {
	PutRecord(ctx context.Context, r *store.Record) error
}, t *domain.Token) error {
	if t.Source != domain.SourcePeer || t.Device == nil || t.Device.Origin == "" {
		return nil
	}
	b, err := json.Marshal(peerLink{Origin: t.Device.Origin})
	if err != nil {
		return err
	}
	return st.PutRecord(ctx, &store.Record{Kind: KindPeerLink, ID: t.ID, Scope: "user", ScopeID: t.UserID, Data: b})
}

// signIn tells one sign-in of a person from another: every renewal keeps when and where it was. Tokens
// kild link got before Kild noted the time begin with the one that is renewed first, so what such a token was
// renewed to before that update is not found from it: it is on the list under its own name.
func signIn(t *domain.Token) (since time.Time, where string) {
	if since = t.Device.Since; since.IsZero() {
		since = t.CreatedAt
	}
	return since.UTC(), t.Device.Origin + " " + t.Device.Hostname
}

// siblings are the other working tokens that grew from the sign-in old is from.
func siblings(all []*domain.Token, old *domain.Token, now time.Time) []*domain.Token {
	if old.Source == "" || old.Device == nil {
		return nil
	}
	var out []*domain.Token
	since, where := signIn(old)
	for _, t := range all {
		if t.ID == old.ID || t.Source != old.Source || !Active(t, now) || t.Device == nil {
			continue
		}
		if s, w := signIn(t); s.Equal(since) && w == where {
			out = append(out, t)
		}
	}
	return out
}

// endSiblings revokes what else grew from the sign-in old is from, and says how many that were. The
// old token works a while longer after a renewal; without this, whoever stole it could renew it again
// and again and hold many. If the owner's is among them, they are signed out there, which is how they notice.
func endSiblings(ctx context.Context, tx store.Tx, all []*domain.Token, old *domain.Token, now time.Time) (int, error) {
	list := siblings(all, old, now)
	for n, t := range list {
		if err := tx.RevokeToken(ctx, t.ID); err != nil {
			return n, err
		}
	}
	return len(list), nil
}

// Current is the token of this id while it works, or, of a sign-in with kild link, what the CLI renewed it
// to; else store.ErrNotFound.
// shortcut: a renewed token is forgotten tokens.prune.after its end, and what still names it then is over;
// keep the sign-in instead of the id when something is to outlast that.
func (s *Service) Current(ctx context.Context, userID, id string) (*domain.Token, error) {
	all, err := s.st.ListTokens(ctx, userID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	i := slices.IndexFunc(all, func(t *domain.Token) bool { return t.ID == id })
	if i >= 0 && Active(all[i], now) {
		return all[i], nil
	}
	if i >= 0 && all[i].Source == SourceCLI {
		if list := siblings(all, all[i], now); len(list) > 0 {
			return list[0], nil
		}
	}
	return nil, store.ErrNotFound
}

// Revoke ends one of a person's tokens. Of an access for another Kild, and of a sign-in with kild link, it
// ends every renewal as well: whoever was tricked into giving one knows its first id, from the message,
// and a thief renews at once.
func (s *Service) Revoke(ctx context.Context, userID, id string) error {
	return s.st.Tx(ctx, func(tx store.Tx) error {
		all, err := tx.ListTokens(ctx, userID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(all, func(t *domain.Token) bool { return t.ID == id })
		if i < 0 {
			return store.ErrNotFound
		}
		n, err := endSiblings(ctx, tx, all, all[i], s.now())
		if err != nil {
			return err
		}
		if err := tx.RevokeToken(ctx, id); err != nil && (n == 0 || !errors.Is(err, store.ErrNotFound)) { // it may be over while its renewal works
			return err
		}
		return nil
	})
}

// CutOff ends everything the page at origin holds or is about to get: sign-ins under way or
// approved, and every access, also of people who are disabled now. In one transaction, because an
// access may be renewed meanwhile, and that is one too: it comes first and is found here, or it comes
// after and is refused. It returns how many accesses and sign-ins it ended.
func (s *Service) CutOff(ctx context.Context, origin string) (int, error) {
	n := 0
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		var err error
		if n, err = dropDevices(ctx, tx, func(d *deviceRec) bool { return d.Origin == origin }); err != nil {
			return err
		}
		list, err := peerAccesses(ctx, tx, s.now(), true)
		if err != nil {
			return err
		}
		for _, a := range list {
			if a.Origin != origin {
				continue
			}
			if err := tx.RevokeToken(ctx, a.Token.ID); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Ended is what CutOffMain ended.
type Ended struct {
	Tokens   int // made in sessions that came through the main instance
	Accesses int // of other Kilds' Instances pages
	SignIns  int // under way, that would have given one of the two
}

// CutOffMain ends, in tx, what would outlive the sessions that came through the main instance (D388):
// the tokens made in them, every access that another Kild's Instances page holds here, whatever its
// address, because the main instance may have several, and the sign-ins that would give one or the other.
func CutOffMain(ctx context.Context, tx store.Tx, now time.Time) (Ended, error) {
	var e Ended
	var err error
	if e.SignIns, err = dropDevices(ctx, tx, func(d *deviceRec) bool { return d.Origin != "" || d.Via == domain.SSOMain }); err != nil {
		return e, err
	}
	list, err := peerAccesses(ctx, tx, now, true)
	if err != nil {
		return e, err
	}
	for _, a := range list {
		if err := tx.RevokeToken(ctx, a.Token.ID); err != nil {
			return e, err
		}
		e.Accesses++
	}
	made, err := MadeThroughMain(ctx, tx) // after the accesses: one of them may carry the mark too
	if err != nil {
		return e, err
	}
	for _, t := range made {
		if err := tx.RevokeToken(ctx, t.ID); err != nil {
			return e, err
		}
		e.Tokens++
	}
	return e, nil
}

// WouldEnd counts what CutOffMain would end now, for the question before it.
func WouldEnd(ctx context.Context, st store.Ops, now time.Time) (Ended, error) {
	list, err := peerAccesses(ctx, st, now, true)
	if err != nil {
		return Ended{}, err
	}
	made, err := MadeThroughMain(ctx, st)
	e := Ended{Accesses: len(list)}
	for _, t := range made {
		if !slices.ContainsFunc(list, func(a PeerAccess) bool { return a.Token.ID == t.ID }) {
			e.Tokens++
		}
	}
	return e, err
}

// MadeThroughMain lists the working tokens made in sessions that came through the main instance.
func MadeThroughMain(ctx context.Context, st store.Ops) ([]*domain.Token, error) {
	ms, ok := st.(interface {
		ListMainTokens(ctx context.Context) ([]*domain.Token, error)
	})
	if !ok {
		return nil, nil // an engine without sign-in providers has none
	}
	return ms.ListMainTokens(ctx)
}

// dropDevices deletes the sign-ins that could still give a token and that match.
func dropDevices(ctx context.Context, st store.Ops, match func(*deviceRec) bool) (int, error) {
	codes := []string{}
	for page := (store.Page{Limit: 500}); ; {
		l, err := st.ListRecords(ctx, store.RecordFilter{Kind: KindDevice}, page)
		if err != nil {
			return 0, err
		}
		for _, r := range l.Items {
			var d deviceRec
			if json.Unmarshal(r.Data, &d) == nil && match(&d) && (d.State == DevicePending || d.State == DeviceApproved) {
				codes = append(codes, r.ID)
			}
		}
		if l.Next == "" {
			break
		}
		page.After = l.Next
	}
	for _, c := range codes {
		if err := st.DeleteRecord(ctx, KindDevice, c); err != nil {
			return 0, err
		}
	}
	return len(codes), nil
}

// PeerAccess is one token that another Kild's Instances page holds.
type PeerAccess struct {
	Origin string
	Token  *domain.Token
}

// PeerAccesses lists the working tokens of other Kilds' Instances pages, and forgets the rest.
// One query for the links, one for the people and one for each person's tokens.
// shortcut: a query per person, fine for the few who allowed one; ListTokens for many when it is not.
func (s *Service) PeerAccesses(ctx context.Context) ([]PeerAccess, error) {
	return peerAccesses(ctx, s.st, s.now(), false)
}

// peerAccesses with disabled also lists those of people who are disabled now: they work again when the person is let in again.
func peerAccesses(ctx context.Context, st store.Ops, now time.Time, disabled bool) ([]PeerAccess, error) {
	byUser := map[string][]*store.Record{}
	for page := (store.Page{Limit: 500}); ; {
		l, err := st.ListRecords(ctx, store.RecordFilter{Kind: KindPeerLink}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			byUser[r.ScopeID] = append(byUser[r.ScopeID], r)
		}
		if l.Next == "" {
			break
		}
		page.After = l.Next
	}
	var out []PeerAccess
	users, err := st.GetUsers(ctx, slices.Collect(maps.Keys(byUser)))
	if err != nil {
		return nil, err
	}
	for userID, links := range byUser {
		var list []*domain.Token
		if u := users[userID]; u != nil {
			if u.DisabledAt != nil && !disabled {
				continue // they may be let in again: kept, but nothing of theirs works
			}
			if list, err = st.ListTokens(ctx, userID); err != nil {
				return nil, err
			}
		}
		for _, r := range links {
			i := slices.IndexFunc(list, func(t *domain.Token) bool { return t.ID == r.ID && Active(t, now) })
			var l peerLink
			if json.Unmarshal(r.Data, &l) == nil && i >= 0 {
				out = append(out, PeerAccess{Origin: l.Origin, Token: list[i]})
			} else if now.Sub(r.CreatedAt) > time.Hour {
				_ = st.DeleteRecord(ctx, KindPeerLink, r.ID)
			}
		}
	}
	slices.SortFunc(out, func(a, b PeerAccess) int {
		return strings.Compare(a.Origin+a.Token.ID, b.Origin+b.Token.ID)
	})
	return out, nil
}
