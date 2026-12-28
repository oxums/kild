package sso

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/connect"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/peers"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/termshare"
	"github.com/lu2000luk/kild/core/tokens"
)

// The main instance (D388): another Kild that signs people in here, because an admin of this one said
// so. It is the provider with the id domain.SSOMain, and it is trusted for one thing, who somebody is
// over there. Everything here assumes that it may have been taken over:
//
//   - a person is found by issuer and subject, never by an address, which its admins can write as they
//     like (OpenID Connect Core 5.7; the mistake known as nOAuth);
//   - an account is connected by somebody who proves they own it, to this instance (main_signin.go);
//   - it gives nobody rights here, and an admin's password comes first (core/auth/main.go);
//   - switching it off, cutting it off or replacing it needs no answer from it, and what it answers
//     after that is worth nothing: every sign-in reads this state again in the transaction that opens
//     the session.
//
// This file sets it up and ends it. core/peerauth is the other side.

const (
	// IssuerPath is where an instance that signs people in for others has its issuer.
	IssuerPath = "/v1/peers/issuer"
	// MainLogoutPath is where it says that somebody signed out everywhere.
	MainLogoutPath = "/v1/peers/main/logout"
	// KindMain is the record with what the provider row has no place for.
	KindMain = "peer.main"
	// KindUnproven marks an account that began with an address nobody proved: the main instance named it.
	// Another provider that says the address is somebody's does not get the account by itself, or
	// whoever made it first would sit in the account of the person who comes later ("Pre-hijacked
	// accounts", USENIX Security 2022).
	KindUnproven = "sso.unproven"

	// ProofType is the type of a signed Proof.
	ProofType = "kild-proof+jwt"

	codePrefix = "kild_main_"
	seenKeys   = 8 // the last keys kept, to know a main instance again that moved
)

const groupInstances = "Instances" // one group with core/peers

var (
	setMainMaxAge = config.NewDuration("peers.signin.max_age", 12*time.Hour, config.GroupOf(groupInstances),
		config.Desc("Signed in on the main instance within", "Coming in through the main instance works when somebody signed in there this recently. After that they enter their password there again."),
		config.UnitOf("ms"), config.Range(float64(5*time.Minute/time.Millisecond), float64(90*24*time.Hour/time.Millisecond)))
	setMainCreate = config.NewBool("peers.signin.create_accounts", false, config.GroupOf(groupInstances),
		config.Desc("Accounts for people of the main instance", "Somebody of the main instance who has no account here gets one, with an empty workspace of their own to deploy in. They choose a password for this instance first. Whoever runs the main instance can make such accounts too, under any address, and a cut-off leaves them: Team, Users marks them until an admin has checked who made them. Off: an admin here invites them."))
	// SetMainCheck bounds every question of one side to the other while somebody waits for it.
	SetMainCheck = config.NewDuration("peers.signin.check_timeout", 2*time.Second, config.GroupOf(groupInstances),
		config.Desc("Main instance answers within", "How long the sign-in page waits for the main instance before it says that it does not answer and leaves you with the password form."),
		config.UnitOf("ms"), config.Range(200, 30_000))
	setMainCheckEvery = config.NewDuration("peers.signin.check_every", 10*time.Second, config.GroupOf(groupInstances),
		config.Desc("Ask the main instance again after", "How long this server remembers whether the main instance answered, so that many open sign-in pages ask it once."),
		config.UnitOf("ms"), config.Range(1_000, 600_000), config.IsAdvanced())
	setMainSkew = config.NewDuration("peers.signin.clock_skew", time.Minute, config.GroupOf(groupInstances),
		config.Desc("Clocks may differ by", "How far the clocks of this server and of the main instance may be apart. Beyond that signing in through it stops and says which clock to look at."),
		config.UnitOf("ms"), config.Range(1_000, 600_000), config.IsAdvanced())
	setMainRefetch = config.NewDuration("peers.signin.key.refetch", time.Minute, config.GroupOf(groupInstances),
		config.Desc("Read its keys at most every", "When the main instance says that somebody signed out, this server reads its public keys again, and not more often than this, so that made-up messages cannot make it hammer the main instance."),
		config.UnitOf("ms"), config.Range(1_000, 3_600_000), config.IsAdvanced())
	// SetKeyRotate is the rhythm of both sides: the main instance's signing key, and the secret an
	// instance that follows shows it.
	SetKeyRotate = config.NewDuration("peers.signin.key.rotate", 90*24*time.Hour, config.GroupOf(groupInstances),
		config.Desc("New sign-in keys every", "The main instance signs with a new key this often, and an instance that follows it changes its secret on the same rhythm. Nobody notices either."),
		config.UnitOf("ms"), config.Range(float64(24*time.Hour/time.Millisecond), float64(3650*24*time.Hour/time.Millisecond)), config.IsAdvanced())
)

// ---- what the two servers say to each other besides OpenID Connect ----

// Hello is a question to <issuer>/register: with a setup code's secret it is the exchange for the
// lasting one, with the lasting one it asks whether the main instance is there and still knows this one.
type Hello struct {
	ClientID       string `json:"clientId"`
	Secret         string `json:"secret"`
	Instance       string `json:"instance"`       // the id of the one that asks
	Callback       string `json:"callback"`       // where people come back to
	Nonce          string `json:"nonce"`          // goes into the proof
	Check          bool   `json:"check"`          // only say what would happen: the setup code still works after it
	NewSecret      bool   `json:"newSecret"`      // it is time for another lasting secret
	Leave          bool   `json:"leave"`          // it follows no longer
	SessionSeconds int64  `json:"sessionSeconds"` // how long a session it opens can live
}

// HelloAnswer is what the main instance says.
type HelloAnswer struct {
	Issuer   string `json:"issuer"`
	Instance string `json:"instance"`
	Name     string `json:"name"`
	Secret   string `json:"secret,omitempty"` // the lasting one, when it was asked for
	Proof    string `json:"proof"`            // Proof, signed with its key
}

// Proof says which instance holds a key: a main instance that moved to another address is known again by it.
type Proof struct {
	Issuer   string `json:"iss"`
	Audience string `json:"aud"`
	Instance string `json:"instance"`
	Nonce    string `json:"nonce"`
}

// SetupCode is what an admin copies from the main instance to the one that will follow it.
type SetupCode struct {
	Issuer   string `json:"i"`
	ClientID string `json:"c"`
	Secret   string `json:"s"`
}

// String is the code as it is copied: one word.
func (c SetupCode) String() string {
	b, _ := json.Marshal(c)
	return codePrefix + base64.RawURLEncoding.EncodeToString(b)
}

func parseSetupCode(raw string) (*SetupCode, error) {
	bad := problem(422, "bad_setup_code", "This is not a whole setup code",
		"It is one long word that begins with "+codePrefix+". On the main instance open Instances, choose Let people sign in there on the card of this one, and copy it with the button. In a terminal there: kild peers main offer")
	raw = strings.Join(strings.Fields(raw), "") // a terminal breaks long lines
	rest, ok := strings.CutPrefix(raw, codePrefix)
	if !ok || len(raw) > 4096 {
		return nil, bad
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	var c SetupCode
	if err != nil || json.Unmarshal(b, &c) != nil || c.Issuer == "" || c.ClientID == "" || c.Secret == "" {
		return nil, bad
	}
	return &c, nil
}

// ---- state ----

// mainState is the record beside the provider row.
type mainState struct {
	// Epoch is new whenever it is switched on or off, cut off or replaced. A sign-in under way remembers
	// the one it began in.
	Epoch    string            `json:"epoch"`
	Instance string            `json:"instance"`
	Callback string            `json:"callback"`
	Keys     []jose.JSONWebKey `json:"keys"` // public ones it signed with, newest last
	SecretAt time.Time         `json:"secretAt"`
	Since    time.Time         `json:"since"`
	By       string            `json:"by"`
	End      *MainEnd          `json:"end,omitempty"` // set: nobody comes in this way
	// CutAt is when a main instance, this one or an earlier one, was last cut off. It stays when another
	// one is used: what was made before it counts for nothing (MainCutAt).
	CutAt time.Time `json:"cutAt,omitzero"`
}

// MainEnd is how signing in through the main instance ended.
type MainEnd struct {
	Why      string    `json:"why" enum:"off,cut_off,ended" doc:"off: switched off here. cut_off: cut off here. ended: the main instance knows this one no longer."`
	At       time.Time `json:"at"`
	By       string    `json:"by,omitempty" doc:"Who did it. Empty: somebody on the server itself, or the main instance."`
	Sessions int       `json:"sessions" doc:"Sessions that ended with it."`
	Made     int       `json:"made" doc:"Access tokens, terminal links and kild connect tunnels that ended with it, made in such sessions."`
	Accesses int       `json:"accesses" doc:"Accesses of other Kilds' Instances pages that ended with it."`
	SignIns  int       `json:"signIns" doc:"Sign-ins of a CLI or another Kild that were under way and ended with it."`
	Accounts int       `json:"accounts" doc:"Accounts that people of the main instance made here themselves (peers.signin.create_accounts) and whose address nobody checked. They did not end: whoever chose the password still gets in."`
}

// loadMain reads both halves. store.ErrNotFound: there is no main instance.
func loadMain(ctx context.Context, ops store.Ops) (*domain.SSOProvider, *mainState, error) {
	ts, err := ssoStore(ops)
	if err != nil {
		return nil, nil, store.ErrNotFound
	}
	pv, err := ts.GetSSOProvider(ctx, domain.SSOMain)
	if err != nil {
		return nil, nil, err
	}
	r, err := ops.GetRecord(ctx, KindMain, domain.SSOMain)
	if err != nil {
		return nil, nil, err
	}
	var st mainState
	if err := json.Unmarshal(r.Data, &st); err != nil {
		return nil, nil, fmt.Errorf("record %s: %w", KindMain, err)
	}
	return pv, &st, nil
}

func putMain(ctx context.Context, tx store.Tx, st *mainState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return tx.PutRecord(ctx, &store.Record{Kind: KindMain, ID: domain.SSOMain, Scope: "instance", Data: b})
}

func errMainGone() *Problem {
	return problem(409, "main_gone", "This sign-in does not count any more",
		"Signing in through the main instance was switched off, cut off or changed here while you were on the way. Sign in with your password for this instance.")
}

// errMainChanged is errMainGone for an admin who was setting it up. used: the setup code does not work any more.
func errMainChanged(used bool) *Problem {
	again := "do it once more."
	if used {
		again = "make a new setup code on the main instance: the one you entered is used up."
	}
	return problem(409, "main_changed", "The main instance was changed here meanwhile",
		"Somebody switched it on or off, cut it off or chose another one while this waited for its answer, so nothing was saved. Look at the Instances page, or run: kild peers main status. If you still want this, "+again)
}

// Follows says whether people sign in here through a main instance: this one cannot be one then.
func Follows(ctx context.Context, ops store.Ops) (name string, yes bool, err error) {
	pv, st, err := loadMain(ctx, ops)
	if errors.Is(err, store.ErrNotFound) {
		return "", false, nil
	}
	return nameOf(pv), err == nil && pv.Enabled && st.End == nil, err
}

// MainInstance is the id of the instance that signs people in here, "" when none does.
func MainInstance(ctx context.Context, ops store.Ops) (string, error) {
	pv, st, err := loadMain(ctx, ops)
	if errors.Is(err, store.ErrNotFound) || err == nil && (!pv.Enabled || st.End != nil) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return st.Instance, nil
}

// MainCutAt is when a main instance was last cut off, zero when none ever was. Tokens that no table has
// (core/toolcache) are checked with it.
func MainCutAt(ctx context.Context, ops store.Ops) (time.Time, error) {
	_, st, err := loadMain(ctx, ops)
	if errors.Is(err, store.ErrNotFound) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return st.CutAt, nil
}

func nameOf(pv *domain.SSOProvider) string {
	if pv == nil {
		return ""
	}
	return pv.Name
}

// ---- setting it up ----

// MainPlan is what a setup code would do, said before anything is saved.
type MainPlan struct {
	Name       string `json:"name"`
	URL        string `json:"url"`
	InstanceID string `json:"instanceId"`
	Admins     string `json:"admins" enum:"confirm,allow,never" doc:"What owners and admins here do after signing in over there (peers.signin.admins)."`
	Moved      bool   `json:"moved" doc:"It is the main instance this one had, at a new address: it signs with a key that is known here."`
	Stay       int    `json:"stay" doc:"People who stay connected to their account over there."`
	Again      int    `json:"again" doc:"People who connect their account once more, because this is another main instance."`
}

func (s *Service) mainAdmin(ctx context.Context, p *auth.Principal) error {
	if err := s.admin(ctx, p); err != nil {
		return err
	}
	return s.auth.Lasting(p) // whoever came in through it proves first that they get in without it
}

func (s *Service) pageOff() error {
	if s.peers == nil || !peers.SetEnabled.Get(s.cfg, config.Instance) {
		return problem(403, "peers_off", "The Instances page is turned off", "An admin turns it on with peers.enabled in Settings, or: kild config set peers.enabled true")
	}
	return nil
}

// mayFollow refuses a main instance for one that is a main instance itself.
func (s *Service) mayFollow() error {
	if err := s.pageOff(); err != nil {
		return err
	}
	if s.issues == nil || !s.issues() {
		return nil
	}
	return problem(409, "is_main_itself", "This instance signs people in on others",
		"An instance is either the main one or uses one: otherwise somebody two machines away would decide who gets in here, and nobody could see it. Switch off Sign people in on my other instances on the Instances page first, or run: kild config set peers.signin.issue false")
}

// UseMain takes a setup code: the main instance's admin made it for this instance, and an admin of this
// one enters it here. With check nothing is saved and the code still works afterwards.
func (s *Service) UseMain(ctx context.Context, r *http.Request, p *auth.Principal, code string, check bool) (*MainPlan, error) {
	if err := s.mainAdmin(ctx, p); err != nil {
		return nil, err
	}
	if err := s.mayFollow(); err != nil {
		return nil, err
	}
	c, err := parseSetupCode(code)
	if err != nil {
		return nil, err
	}
	base, err := s.peers.Address(strings.TrimSuffix(c.Issuer, IssuerPath))
	if err != nil {
		return nil, err
	}
	if base+IssuerPath != c.Issuer {
		return nil, problem(422, "bad_setup_code", "This is not a setup code of a Kild", "It names "+peers.Clean(c.Issuer, 120)+", which is not where a Kild signs people in. Copy the code from the main instance once more.")
	}
	// Read before it is asked: a hostile one holds its answer back until it was cut off here.
	epoch, err := mainEpoch(ctx, s.st)
	if err != nil {
		return nil, err
	}
	if _, err := s.fetchKeys(ctx, base); err != nil { // while the code is still good
		return nil, err
	}
	self := s.peers.Self(ctx)
	q := Hello{ClientID: c.ClientID, Secret: c.Secret, Instance: self, Callback: s.RedirectURI(r, domain.SSOMain), Nonce: randString(24), Check: check,
		SessionSeconds: s.sessionSeconds()}
	var a HelloAnswer
	if err := s.peers.Ask(ctx, http.MethodPost, base, IssuerPath+"/register", q, &a); err != nil {
		if is := peers.CodeOf(err); is == "unknown_client" || is == "invalid_client" {
			return nil, problem(409, "setup_code_over", "This setup code does not work any more",
				"It works once and not for long, and a newer one replaces it. Make a new one on the main instance: Instances, the menu of the card of this one, Let people sign in there. In a terminal there: kild peers main offer")
		}
		return nil, err
	}
	a.Name = peers.Clean(a.Name, 60)
	switch {
	case a.Instance == self:
		return nil, problem(409, "main_is_self", "That is this instance", base+" leads back to the Kild you are using. The main instance is another one. If it is another machine, it was restored from this one's backup and the two cannot be told apart.")
	case !peers.IsInstance(a.Instance) || a.Name == "":
		return nil, problem(502, "not_kild", "Something else answers there", base+" did not answer as a Kild does. Check that no login page or proxy stands in front of it.")
	case a.Issuer != c.Issuer:
		return nil, movedProblem(a.Name, a.Issuer, false)
	case !check && a.Secret == "":
		return nil, problem(502, "not_kild", "Something else answers there", base+" took the code and sent no key back. Make a new code there and try again.")
	}
	key, keys, err := s.checkProof(ctx, base, q, &a)
	if err != nil {
		return nil, err
	}
	former := s.formerKeys(ctx, c.Issuer)
	plan := &MainPlan{Name: a.Name, URL: base, InstanceID: a.Instance, Admins: s.auth.MainAdmins()}
	var left *domain.SSOProvider
	var was *mainState
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		left = nil
		ts, err := ssoStore(tx)
		if err != nil {
			return err
		}
		old, st, err := loadMain(ctx, tx)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if now, err := mainEpoch(ctx, tx); err != nil {
			return err
		} else if now != epoch {
			return errMainChanged(!check)
		}
		people, err := ts.ListSSOProviderIdentities(ctx, domain.SSOMain)
		if err != nil {
			return err
		}
		same := old != nil && st.knows(key)
		if former != nil {
			same = (&mainState{Keys: former}).knows(key)
		}
		plan.Moved = same && old.Issuer != a.Issuer
		if plan.Stay = len(people); !same {
			plan.Stay, plan.Again = 0, len(people)
		}
		if check {
			return nil
		}
		sealed, err := s.st.Sealer().Seal(ctx, tx, secrets.Instance, secretAD(domain.SSOMain), []byte(a.Secret))
		if err != nil {
			return err
		}
		pv := &domain.SSOProvider{ID: domain.SSOMain, Kind: domain.SSOOIDC, Name: a.Name, Issuer: a.Issuer, ClientID: c.ClientID, ClientSecret: sealed, Enabled: true}
		now := s.now().UTC()
		next := &mainState{Epoch: randString(18), Instance: a.Instance, Callback: q.Callback, SecretAt: now, Since: now, By: p.User.ID}
		if st != nil {
			next.CutAt = st.CutAt
		}
		ended := 0
		if same {
			next.Keys = st.Keys
			err = ts.UpdateSSOProvider(ctx, pv)
		} else {
			// Another one: a subject means something only at its issuer, so every connection goes with the
			// row, and the sessions, which have no foreign key to it, first.
			if ended, err = ts.DeleteSSOSessions(ctx, domain.SSOMain, "", ""); err != nil {
				return err
			}
			if old != nil {
				if err := ts.DeleteSSOProvider(ctx, domain.SSOMain); err != nil {
					return err
				}
				if old.Enabled {
					left, was = old, st
				}
			}
			err = ts.CreateSSOProvider(ctx, pv)
		}
		if err != nil {
			return err
		}
		next.learn(key, keys)
		if err := putMain(ctx, tx, next); err != nil {
			return err
		}
		if err := tx.Emit(mainEvent(ctx, "peer.main_changed")); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "peer.signin.used", TargetKind: "instance", TargetID: a.Instance, TargetName: a.Name,
			After: map[string]any{"name": a.Name, "issuer": a.Issuer, "clientId": c.ClientID, "admins": plan.Admins},
			Meta:  map[string]any{"moved": plan.Moved, "stayConnected": plan.Stay, "connectAgain": plan.Again, "sessions": ended}})
	})
	if err != nil {
		return nil, err
	}
	if !check {
		if left != nil {
			s.sayLeft(ctx, left, was)
		}
		s.forgetMain()
		s.onMain(ctx, "used", plan.Name, p.User.Name)
	}
	return plan, nil
}

// mainEpoch is the epoch it is in, "" when there is no main instance.
func mainEpoch(ctx context.Context, ops store.Ops) (string, error) {
	_, st, err := loadMain(ctx, ops)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return st.Epoch, nil
}

func mainEvent(ctx context.Context, kind string) domain.Event {
	return store.NewEvent(ctx, domain.TopicInstance, kind, domain.SSOMain, nil)
}

// movedProblem: it names another address than the one it was asked at. known: it proved with a key it
// signed with before that it is the same one.
func movedProblem(name, to string, known bool) *Problem {
	to = peers.Clean(strings.TrimSuffix(to, IssuerPath), 120)
	who := "It signs with a key that is known here, so it is the same one, and everybody stays connected."
	if !known {
		who = "Nothing proves that it is still the same one: ask its admin before you do."
	}
	return problem(409, "main_moved", name+" now calls itself "+to,
		"Its address is part of who it is, so signing in through it stops here until an admin says that this is right. On "+name+" open Instances, make a new setup code for this instance, and enter it here. "+who)
}

// formerKeys are the keys that the main instance used here publishes now at its address, when a setup code names
// another one: a key that it took back does not prove that it moved, because somebody else may have it. nil: it
// does not answer, or was cut off and is a stranger, so what is known here decides.
func (s *Service) formerKeys(ctx context.Context, issuer string) []jose.JSONWebKey {
	pv, st, err := loadMain(ctx, s.st)
	if err != nil || pv.Issuer == issuer || len(st.Keys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, SetMainCheck.Get(s.cfg, config.Instance))
	defer cancel()
	keys, _ := s.fetchKeys(ctx, strings.TrimSuffix(pv.Issuer, IssuerPath))
	return keys
}

// knows says whether it signed with key before.
func (st *mainState) knows(key *jose.JSONWebKey) bool {
	want, err := key.Thumbprint(crypto.SHA256)
	if err != nil {
		return false
	}
	for i := range st.Keys {
		if got, err := st.Keys[i].Thumbprint(crypto.SHA256); err == nil && string(got) == string(want) {
			return true
		}
	}
	return false
}

// learn keeps key, which it signed with, and forgets those that are not among published, the ones it
// publishes now: it took them back, or somebody else may have them. It says whether that changed anything.
func (st *mainState) learn(key *jose.JSONWebKey, published []jose.JSONWebKey) bool {
	now := mainState{Keys: published}
	before := len(st.Keys)
	st.Keys = slices.DeleteFunc(st.Keys, func(k jose.JSONWebKey) bool { return !now.knows(&k) })
	if st.knows(key) {
		return len(st.Keys) != before
	}
	st.Keys = append(st.Keys, key.Public())
	if n := len(st.Keys) - seenKeys; n > 0 {
		st.Keys = st.Keys[n:]
	}
	return true
}

// checkProof verifies that the instance that answered q holds the private half of a key it publishes, and
// returns that one and all of them.
func (s *Service) checkProof(ctx context.Context, base string, q Hello, a *HelloAnswer) (*jose.JSONWebKey, []jose.JSONWebKey, error) {
	keys, err := s.fetchKeys(ctx, base)
	if err != nil {
		return nil, nil, err
	}
	key, why := readProof(q, a, keys)
	if key == nil {
		return nil, nil, problem(502, "bad_proof", "It did not prove who it is",
			fmt.Sprintf("%s answered, but %s. Something between the two servers changes the answers, or its keys were just replaced: try again, and if it repeats, look at that server's log.", base, why))
	}
	return key, keys, nil
}

// readProof is the one of keys that signed the proof in a, or why none did.
func readProof(q Hello, a *HelloAnswer, keys []jose.JSONWebKey) (*jose.JSONWebKey, string) {
	payload, key, typ, err := verifyJWS(a.Proof, keys)
	if err != nil {
		return nil, "its signature does not fit the keys it publishes"
	}
	var pr Proof
	if json.Unmarshal(payload, &pr) != nil || typ != ProofType || pr.Issuer != a.Issuer || pr.Instance != a.Instance || pr.Audience != q.ClientID || pr.Nonce != q.Nonce {
		return nil, "what it signed is not the answer to this question"
	}
	return key, ""
}

// ---- its keys ----

// fetchKeys reads the public keys the instance at base signs with.
func (s *Service) fetchKeys(ctx context.Context, base string) ([]jose.JSONWebKey, error) {
	var raw struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := s.peers.Ask(ctx, http.MethodGet, base, IssuerPath+"/keys", nil, &raw); err != nil {
		return nil, err
	}
	var out []jose.JSONWebKey
	for _, b := range raw.Keys {
		var k jose.JSONWebKey
		if k.UnmarshalJSON(b) != nil { // a kind this version does not know
			continue
		}
		if pub, ok := k.Key.(*ecdsa.PublicKey); ok && pub.Curve == elliptic.P256() && k.KeyID != "" {
			out = append(out, k)
		}
	}
	return out, nil
}

var errKey = errors.New("no published key fits the signature")

// verifyJWS checks one signature: ES256 and nothing else, whatever the token says of itself, by the
// published key it names.
func verifyJWS(raw string, keys []jose.JSONWebKey) (payload []byte, key *jose.JSONWebKey, typ string, err error) {
	sig, err := jose.ParseSignedCompact(raw, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return nil, nil, "", err
	}
	for i := range keys {
		if keys[i].KeyID != sig.Signatures[0].Protected.KeyID {
			continue
		}
		if payload, err = sig.Verify(keys[i].Key); err == nil {
			typ, _ = sig.Signatures[0].Protected.ExtraHeaders[jose.HeaderType].(string)
			return payload, &keys[i], typ, nil
		}
	}
	return nil, nil, "", errKey
}

// mainKeys is go-oidc's KeySet for the main instance. The library's own would keep a key as long as the
// discovery is cached; here they are read when they are needed, so that a key that was dropped over
// there counts for nothing here at once.
type mainKeys struct {
	keys func(ctx context.Context) ([]jose.JSONWebKey, error)
	all  []jose.JSONWebKey
	key  *jose.JSONWebKey // the one that fitted
	typ  string
	err  error // why the keys could not be read
}

func (k *mainKeys) VerifySignature(ctx context.Context, raw string) ([]byte, error) {
	keys, err := k.keys(ctx)
	if err != nil {
		k.err = err
		return nil, err
	}
	payload, key, typ, err := verifyJWS(raw, keys)
	k.all, k.key, k.typ = keys, key, typ
	return payload, err
}

func (s *Service) mainVerifier(pv *domain.SSOProvider, keys *mainKeys) *oidc.IDTokenVerifier {
	// Its times are checked here, with peers.signin.clock_skew and words that help (main_signin.go).
	return oidc.NewVerifier(pv.Issuer, keys, &oidc.Config{ClientID: pv.ClientID, SupportedSigningAlgs: []string{string(jose.ES256)}, SkipExpiryCheck: true})
}

// ---- ending it ----

// MainOff switches it off: nobody comes in through it, and every session that did ends. The people stay
// connected for the day it is switched on again. It asks the main instance nothing.
func (s *Service) MainOff(ctx context.Context, p *auth.Principal) (*MainEnd, error) {
	if err := s.mainAdmin(ctx, p); err != nil {
		return nil, err
	}
	end := &MainEnd{Why: "off", At: s.now().UTC(), By: p.User.Name}
	var left *domain.SSOProvider
	var was *mainState
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		left = nil
		ts, _ := ssoStore(tx)
		pv, st, err := loadMain(ctx, tx)
		if err != nil {
			return errNoMain(err)
		}
		if !pv.Enabled {
			end = st.End
			return nil
		}
		left, was = pv, st
		if end.Sessions, err = ts.DeleteSSOSessions(ctx, domain.SSOMain, "", ""); err != nil {
			return err
		}
		pv.Enabled, st.Epoch, st.End = false, randString(18), end
		if err := ts.UpdateSSOProvider(ctx, pv); err != nil {
			return err
		}
		if err := putMain(ctx, tx, st); err != nil {
			return err
		}
		if err := tx.Emit(mainEvent(ctx, "peer.main_changed")); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "peer.signin.off", TargetKind: "instance", TargetID: st.Instance, TargetName: pv.Name,
			Meta: map[string]any{"sessions": end.Sessions}})
	})
	if err != nil {
		return nil, err
	}
	if left != nil {
		s.sayLeft(ctx, left, was) // first: forgetMain may end this very request
		s.forgetMain()
		s.onMain(ctx, "off", left.Name, p.User.Name)
	}
	return end, nil
}

// sayLeft tells the main instance that this one does not follow it any more, so that its page says so.
// Nothing waits for it, and nothing depends on it.
func (s *Service) sayLeft(ctx context.Context, pv *domain.SSOProvider, st *mainState) {
	secret, err := s.clientSecret(ctx, pv)
	if err != nil {
		return
	}
	q := Hello{ClientID: pv.ClientID, Secret: secret, Instance: s.peers.Self(ctx), Callback: st.Callback, Nonce: randString(24), Leave: true} // the address it knows, wherever this one is now
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), SetMainCheck.Get(s.cfg, config.Instance))
	go func() {
		defer cancel()
		_ = s.peers.Ask(ctx, http.MethodPost, strings.TrimSuffix(pv.Issuer, IssuerPath), IssuerPath+"/register", q, nil)
	}()
}

func errNoMain(err error) error {
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return problem(404, "no_main", "There is no main instance", "Nobody signs in here through another Kild. To use one, open Instances and choose Use a main instance, or run: kild peers main use <setup code>")
}

// MainOn switches it on again after it was switched off here. A main instance that was cut off needs a
// new setup code, and so does one that forgot this instance.
func (s *Service) MainOn(ctx context.Context, p *auth.Principal) error {
	if err := s.mainAdmin(ctx, p); err != nil {
		return err
	}
	if err := s.mayFollow(); err != nil {
		return err
	}
	pv, st, err := loadMain(ctx, s.st)
	if err != nil {
		return errNoMain(err)
	}
	if pv.Enabled && st.End == nil {
		return nil
	}
	if pv.ClientSecret == "" {
		return problem(409, "needs_setup_code", "It needs a new setup code", pv.Name+" was cut off, so nothing that it had here counts any more. On "+pv.Name+" open Instances, make a setup code for this instance, and enter it here. Everybody connects their account once more.")
	}
	if err := s.greet(ctx, pv, st); err != nil && peers.CodeOf(err) == "unknown_client" { // silent is no reason to stay off
		return err
	}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		ts, _ := ssoStore(tx)
		pv, now, err := loadMain(ctx, tx)
		if err != nil {
			return errNoMain(err)
		}
		if now.Epoch != st.Epoch || pv.ClientSecret == "" {
			return errMainChanged(false)
		}
		pv.Enabled, now.Epoch, now.End = true, randString(18), nil
		if err := ts.UpdateSSOProvider(ctx, pv); err != nil {
			return err
		}
		if err := putMain(ctx, tx, now); err != nil {
			return err
		}
		if err := tx.Emit(mainEvent(ctx, "peer.main_changed")); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "peer.signin.used", TargetKind: "instance", TargetID: now.Instance, TargetName: pv.Name,
			Meta: map[string]any{"again": true}})
	})
	if err == nil {
		s.forgetMain()
		s.onMain(ctx, "used", pv.Name, p.User.Name)
	}
	return err
}

// CutOff is MainOff for the day the main instance is not trusted any more.
func (s *Service) CutOff(ctx context.Context, p *auth.Principal) (*MainEnd, error) {
	if err := s.mainAdmin(ctx, p); err != nil {
		return nil, err
	}
	name, _, _ := Follows(ctx, s.st)
	end, err := CutOffMain(ctx, s.st, s.cfg, p.User, s.now())
	if err != nil {
		return nil, err
	}
	s.forgetMain()
	s.onMain(ctx, "cut_off", name, p.User.Name)
	return end, nil
}

// JobCutOff is what kild peers main cut-off leaves on the server's host for the server that runs beside it, or
// starts later: another process hears nothing of a change by itself.
const JobCutOff = "peer.main_cut_off"

// HeardCutOff is that job. What is still open ends now, and the admins hear of it.
func (s *Service) HeardCutOff(ctx context.Context, j *domain.Job) error {
	var name string
	if err := json.Unmarshal(j.Args, &name); err != nil {
		return jobs.Permanent(err)
	}
	s.forgetMain()
	if s.peers != nil && s.peers.Publish != nil {
		s.peers.Publish(mainEvent(ctx, "peer.signin_cut_off"))
	}
	s.onMain(ctx, "cut_off", name, "Somebody on the server itself")
	return nil
}

// CutOffMain ends, in one transaction and without asking the main instance, everything that came in
// through it: the sessions, what was made in them (access tokens, terminal links, tunnels), every access of
// an Instances page, whatever its address, and the sign-ins under way. Its secret and its keys are
// forgotten too, so it comes back only with a new setup code and as a stranger. by is nil on the server's
// host, where it runs beside the server or without it (kild peers main cut-off).
func CutOffMain(ctx context.Context, st store.Store, cfg *config.Resolver, by *domain.User, now time.Time) (*MainEnd, error) {
	end := &MainEnd{Why: "cut_off", At: now.UTC()}
	entry := audit.Entry{Action: "peer.signin.cut_off", TargetKind: "instance", ActorID: "system"}
	where := "the dashboard or the API"
	if by != nil {
		end.By, entry.ActorID = by.Name, by.ID
	} else {
		where = "kild peers main cut-off on the server's host"
	}
	err := st.Tx(ctx, func(tx store.Tx) error {
		pv, ms, err := loadMain(ctx, tx)
		if err != nil {
			return errNoMain(err)
		}
		ts, _ := ssoStore(tx)
		if end.Sessions, err = ts.DeleteSSOSessions(ctx, domain.SSOMain, "", ""); err != nil {
			return err
		}
		more, err := tokens.CutOffMain(ctx, tx, now)
		if err != nil {
			return err
		}
		links, err := termshare.CutOffMain(ctx, tx, now)
		if err != nil {
			return err
		}
		tunnels, err := connect.CutOffMain(ctx, tx, now)
		if err != nil {
			return err
		}
		end.Made, end.Accesses, end.SignIns = more.Tokens+links+tunnels, more.Accesses, more.SignIns
		if end.Accounts, err = unproven(ctx, tx); err != nil {
			return err
		}
		if by == nil {
			if _, err := jobs.Enqueue(ctx, tx, cfg, JobCutOff, pv.Name, jobs.Priority(-1)); err != nil { // before whatever waits
				return err
			}
		}
		pv.Enabled, pv.ClientSecret = false, ""
		if err := ts.UpdateSSOProvider(ctx, pv); err != nil {
			return err
		}
		ms.Epoch, ms.Keys, ms.End, ms.CutAt = randString(18), nil, end, end.At
		if err := putMain(ctx, tx, ms); err != nil {
			return err
		}
		if err := tx.Emit(mainEvent(ctx, "peer.signin_cut_off")); err != nil {
			return err
		}
		entry.TargetID, entry.TargetName = ms.Instance, pv.Name
		entry.Meta = map[string]any{"sessions": end.Sessions, "made": end.Made, "accesses": end.Accesses, "signIns": end.SignIns, "accountsLeft": end.Accounts, "since": ms.Since, "from": where}
		return audit.RecordWith(ctx, cfg, tx, entry)
	})
	if err != nil {
		return nil, err
	}
	return end, nil
}

// WouldCutOff names the main instance and counts what CutOffMain would end now.
func WouldCutOff(ctx context.Context, st store.Store, now time.Time) (name string, end MainEnd, err error) {
	pv, _, err := loadMain(ctx, st)
	if err != nil {
		return "", end, errNoMain(err)
	}
	end, err = wouldEnd(ctx, st, now)
	return pv.Name, end, err
}

func wouldEnd(ctx context.Context, st store.Store, now time.Time) (end MainEnd, err error) {
	ts, err := ssoStore(st)
	if err != nil {
		return end, err
	}
	open, err := ts.ListSSOSessions(ctx, domain.SSOMain)
	if err != nil {
		return end, err
	}
	more, err := tokens.WouldEnd(ctx, st, now)
	if err != nil {
		return end, err
	}
	links, err := termshare.WouldEnd(ctx, st, now)
	if err != nil {
		return end, err
	}
	tunnels, err := connect.WouldEnd(ctx, st, now)
	if err != nil {
		return end, err
	}
	end.Sessions, end.Made, end.Accesses = len(open), more.Tokens+links+tunnels, more.Accesses
	end.Accounts, err = unproven(ctx, st)
	return end, err
}

// Unproven are those of users that people of the main instance made here themselves, with an address that
// nobody checked.
func Unproven(ctx context.Context, ops store.Ops, users []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(users) == 0 {
		return out, nil
	}
	l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: KindUnproven, Scope: "user", ScopeIDs: users}, store.Page{Limit: len(users)})
	for _, r := range l.Items {
		out[r.ID] = true
	}
	return out, err
}

// AddressChecked is an admin's word that the person with u's address made the account. From then on a provider
// that confirms the address may connect to it (sso.link_by_email), and a cut-off does not name it any more.
func (s *Service) AddressChecked(ctx context.Context, u *domain.User) error {
	return s.st.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, KindUnproven, u.ID); errors.Is(err, store.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "user.address_checked", TargetKind: "user", TargetID: u.ID, TargetName: u.Email})
	})
}

// unproven counts the accounts that people of the main instance made here and whose address nobody
// checked. Whoever runs it could make them, and knows their passwords.
func unproven(ctx context.Context, ops store.Ops) (n int, err error) {
	for page := (store.Page{Limit: 500}); ; {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: KindUnproven}, page)
		if err != nil {
			return 0, err
		}
		n += len(l.Items)
		if page.After = l.Next; l.Next == "" {
			return n, nil
		}
	}
}

// ---- whether it answers ----

// lastHello is what the main instance last said, in one epoch.
type lastHello struct {
	epoch  string
	at     time.Time
	err    error
	silent time.Time // since when it gave no answer at all
}

// isSilent: nobody answered, or something that is no Kild. Anything else is a Kild that said no.
func isSilent(err error) bool {
	e, ok := errors.AsType[*peers.Error](err)
	if !ok {
		return false
	}
	switch e.Code {
	case "unreachable", "timeout", "connection_refused", "no_such_name", "not_kild", "bad_certificate", "no_certificate", "not_tls", "redirect", "too_big", "private_address", "address_refused", "needs_https":
		return true
	}
	return false
}

// hello says whether the main instance signs people in here right now, by an answer that is at most
// peers.signin.check_every old. The error is for people.
func (s *Service) hello(ctx context.Context, pv *domain.SSOProvider, st *mainState) error {
	if err := s.pageOff(); err != nil { // whatever it said last
		return err
	}
	s.asking.Lock() // whoever comes meanwhile waits for the same answer; switching it off does not (forgetMain)
	defer s.asking.Unlock()
	now := s.now()
	l := s.lastHello(st.Epoch)
	if !l.at.IsZero() && now.Sub(l.at) < setMainCheckEvery.Get(s.cfg, config.Instance) {
		return l.err
	}
	err := s.greet(ctx, pv, st)
	next := lastHello{epoch: st.Epoch, at: s.now(), err: err}
	if err != nil && isSilent(err) {
		if next.silent = l.silent; next.silent.IsZero() {
			next.silent = now
		}
	}
	s.mu.Lock()
	s.last = next
	s.mu.Unlock()
	if l.silent.IsZero() != next.silent.IsZero() && s.peers.Publish != nil {
		s.peers.Publish(mainEvent(ctx, "peer.main_silent")) // it went or came back
	}
	return err
}

func (s *Service) lastHello(epoch string) lastHello {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last.epoch != epoch {
		return lastHello{}
	}
	return s.last
}

// mainCallback is where people come back to. The main instance says so when that is not the address any more
// that it knows.
func (s *Service) mainCallback(st *mainState) string {
	if b := s.BaseURL(nil); b != "" {
		return b + CallbackPath(domain.SSOMain)
	}
	return st.Callback // no address is set here: the one that the setup code was entered at
}

// greet asks it once, changes the secret when it is time, and keeps what follows from the answer.
func (s *Service) greet(ctx context.Context, pv *domain.SSOProvider, st *mainState) error {
	wait := SetMainCheck.Get(s.cfg, config.Instance)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait) // a browser that leaves is no silence
	defer cancel()
	base := strings.TrimSuffix(pv.Issuer, IssuerPath)
	secret, err := s.clientSecret(ctx, pv)
	if err != nil {
		return err
	}
	q := Hello{ClientID: pv.ClientID, Secret: secret, Instance: s.peers.Self(ctx), Callback: s.mainCallback(st), Nonce: randString(24),
		NewSecret:      s.now().Sub(st.SecretAt) >= SetKeyRotate.Get(s.cfg, config.Instance),
		SessionSeconds: s.sessionSeconds()}
	var a HelloAnswer
	if err := s.peers.Ask(ctx, http.MethodPost, base, IssuerPath+"/register", q, &a); err != nil {
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return &peers.Error{Status: 502, Code: "timeout", Title: pv.Name + " does not answer", Detail: fmt.Sprintf("%s said nothing within %s (peers.signin.check_timeout). Sign in with your password for this instance.", base, wait)}
		case peers.CodeOf(err) == "no_route":
			return problem(502, "main_other_version", pv.Name+" does not offer this", base+" runs a version of Kild that does not sign people in on other instances. Update it there (sudo kild update), or sign in with your password for this instance.")
		case peers.CodeOf(err) == "unknown_client":
			if e := s.mainEnded(ctx, st.Epoch); e != nil {
				return e
			}
		}
		return err
	}
	key, _ := readProof(q, &a, st.Keys)
	switch {
	case a.Issuer != pv.Issuer:
		return movedProblem(pv.Name, a.Issuer, key != nil)
	case a.Instance != st.Instance:
		return problem(409, "main_other", "Another Kild answers there", base+" is not the instance that was chosen: it was installed anew, or the address belongs to another machine now. Nobody is signed in through it. If that is right, enter a new setup code from it on the Instances page.")
	}
	var keys []jose.JSONWebKey
	if key == nil { // it signs with a new one: the old one may be somebody else's by now
		if key, keys, err = s.checkProof(ctx, base, q, &a); err != nil {
			return err
		}
	}
	if name := peers.Clean(a.Name, 60); keys != nil || q.NewSecret && a.Secret != "" || name != "" && name != pv.Name {
		return s.keepAnswer(ctx, st.Epoch, name, a.Secret, key, keys)
	}
	return nil
}

// sessionSeconds is how long after a sign-in over there somebody can still be signed in here: they may take
// their time to say who they are here, and the session begins only then.
func (s *Service) sessionSeconds() int64 {
	return int64((s.auth.MainSessionMax() + setFlowTTL.Get(s.cfg, config.Instance)) / time.Second)
}

// keepAnswer stores a new secret, a new name, and with keys the ones it publishes now, of which it used key.
func (s *Service) keepAnswer(ctx context.Context, epoch, name, secret string, key *jose.JSONWebKey, keys []jose.JSONWebKey) error {
	return s.st.Tx(context.WithoutCancel(ctx), func(tx store.Tx) error {
		ts, _ := ssoStore(tx)
		pv, st, err := loadMain(ctx, tx)
		if err != nil || st.Epoch != epoch {
			return err // switched off meanwhile: nothing to keep
		}
		if name != "" {
			pv.Name = name
		}
		if secret != "" {
			if pv.ClientSecret, err = s.st.Sealer().Seal(ctx, tx, secrets.Instance, secretAD(domain.SSOMain), []byte(secret)); err != nil {
				return err
			}
			st.SecretAt = s.now().UTC()
		}
		if keys != nil && st.learn(key, keys) || secret != "" {
			if err := putMain(ctx, tx, st); err != nil {
				return err
			}
		}
		return ts.UpdateSSOProvider(ctx, pv)
	})
}

// mainEnded keeps that the main instance does not know this one any more. It stays that way until an
// admin here says otherwise, also when that one is restored from a backup in which it still did.
func (s *Service) mainEnded(ctx context.Context, epoch string) error {
	name := ""
	err := s.st.Tx(context.WithoutCancel(ctx), func(tx store.Tx) error {
		name = ""
		pv, st, err := loadMain(ctx, tx)
		if err != nil || st.Epoch != epoch || st.End != nil {
			return err
		}
		st.End = &MainEnd{Why: "ended", At: s.now().UTC()}
		if err := putMain(ctx, tx, st); err != nil {
			return err
		}
		name = pv.Name
		return tx.Emit(mainEvent(ctx, "peer.main_changed"))
	})
	if err == nil && name != "" {
		s.onMain(context.WithoutCancel(ctx), "ended", name, "")
	}
	return err
}

// forgetMain drops the sign-ins under way. It is the look inside the transaction that decides about them
// (stillMain); this only tidies up, and waits for nobody.
func (s *Service) forgetMain() {
	s.mu.Lock()
	for k, f := range s.flows {
		if f.provider == domain.SSOMain {
			delete(s.flows, k)
		}
	}
	s.arrivals = map[string]*arrival{}
	s.mu.Unlock()
	if s.onEnded != nil {
		s.onEnded()
	}
}

// ---- what people see ----

// MainView is the main instance as admins see it.
type MainView struct {
	State      string     `json:"state" enum:"none,on,silent,problem,ended,off,cut_off" doc:"none: not used. on: people sign in through it. silent: it gives no answer. problem: it answers, but signing in through it does not work. ended: it knows this instance no longer. off, cut_off: ended here."`
	Name       string     `json:"name,omitempty"`
	URL        string     `json:"url,omitempty"`
	InstanceID string     `json:"instanceId,omitempty"`
	Since      *time.Time `json:"since,omitempty" doc:"When an admin here switched it on."`
	By         string     `json:"by,omitempty" doc:"Who did."`
	Silent     *time.Time `json:"silentSince,omitempty" doc:"Since when it gives no answer, as far as this server asked."`
	Title      string     `json:"title,omitempty" doc:"What is wrong, in a few words."`
	Detail     string     `json:"detail,omitempty" doc:"Why, and what to do."`
	End        *MainEnd   `json:"end,omitempty"`
	Connected  int        `json:"connected" doc:"People here whose account is connected to theirs over there."`
	Sessions   int        `json:"sessions" doc:"Open sessions that came through it."`
	Made       int        `json:"made" doc:"What was made in such sessions and still works: access tokens, terminal links and kild connect tunnels."`
	Accesses   int        `json:"accesses" doc:"Working accesses of other Kilds' Instances pages. Cutting it off ends them too."`
	Accounts   int        `json:"accounts" doc:"Accounts that people of the main instance made here themselves (peers.signin.create_accounts) and whose address nobody checked. Cutting it off does not end them."`
	Admins     string     `json:"admins" enum:"confirm,allow,never" doc:"What owners and admins do (peers.signin.admins)."`
	You        bool       `json:"you" doc:"Your own session came through it: switching it off signs you out."`
}

// MainStatus is GET /v1/peers/main.
func (s *Service) MainStatus(ctx context.Context, p *auth.Principal) (*MainView, error) {
	if err := s.admin(ctx, p); err != nil {
		return nil, err
	}
	out := &MainView{State: "none", Admins: s.auth.MainAdmins(), You: p.ThroughMain()}
	pv, st, err := loadMain(ctx, s.st)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	out.Name, out.URL, out.InstanceID, out.Since, out.End = pv.Name, strings.TrimSuffix(pv.Issuer, IssuerPath), st.Instance, &st.Since, st.End
	if u, err := s.st.GetUser(ctx, st.By); err == nil {
		out.By = u.Name
	}
	ts, _ := ssoStore(s.st)
	ids, err := ts.ListSSOProviderIdentities(ctx, domain.SSOMain)
	if err != nil {
		return nil, err
	}
	would, err := wouldEnd(ctx, s.st, s.now())
	if err != nil {
		return nil, err
	}
	out.Connected, out.Sessions, out.Made, out.Accesses, out.Accounts = len(ids), would.Sessions, would.Made, would.Accesses, would.Accounts
	switch {
	case st.End != nil:
		out.State = st.End.Why
	default:
		out.State = "on"
		if err := s.hello(ctx, pv, st); err != nil {
			out.State, out.Title, out.Detail = "problem", pv.Name+" does not answer", err.Error()
			if x, ok := errors.AsType[interface {
				error
				Problem() (int, string, string, string)
			}](err); ok {
				_, _, out.Title, out.Detail = x.Problem()
			}
			if isSilent(err) {
				out.State = "silent"
				if t := s.lastHello(st.Epoch).silent.UTC(); !t.IsZero() {
					out.Silent = &t
				}
			}
		}
	}
	return out, nil
}

// MainDoor is what the sign-in page says about the main instance to anybody.
type MainDoor struct {
	Name   string `json:"name,omitempty" doc:"Empty: this instance has no main one."`
	Open   bool   `json:"open" doc:"Signing in through it works right now."`
	Detail string `json:"detail,omitempty" doc:"Why it does not."`
}

// MainDoor asks the main instance, at most every peers.signin.check_every, for peers.signin.check_timeout.
// ask false only says whether there is one, at once.
func (s *Service) MainDoor(ctx context.Context, ask bool) (*MainDoor, error) {
	pv, st, err := s.mainDoor(ctx, s.st)
	if p := (*Problem)(nil); errors.As(err, &p) {
		return &MainDoor{}, nil
	}
	if err != nil {
		return nil, err
	}
	d := &MainDoor{Name: pv.Name, Open: true}
	if !ask {
		return d, nil
	}
	if err := s.hello(ctx, pv, st); err != nil {
		d.Open, d.Detail = false, shut(pv.Name, err)
	}
	return d, nil
}

// shut is what somebody in front of the sign-in page is told. Why it is so is for the admins (MainStatus).
func shut(name string, err error) string {
	if isSilent(err) {
		return name + " does not answer. Sign in with your password for this instance."
	}
	return name + " does not let people in here right now. Sign in with your password for this instance."
}

// MainPerson is somebody here who is connected to their account on the main instance.
type MainPerson struct {
	UserID string    `json:"userId"`
	Email  string    `json:"email" doc:"The address of their account over there, as the main instance says."`
	Since  time.Time `json:"since"`
	LastAt time.Time `json:"lastAt" doc:"When they last came in that way."`
}

// MainPeople lists them for admins, the latest sign-in first.
func (s *Service) MainPeople(ctx context.Context, p *auth.Principal) ([]MainPerson, error) {
	if err := s.admin(ctx, p); err != nil {
		return nil, err
	}
	out := []MainPerson{}
	ts, err := ssoStore(s.st)
	if err != nil {
		return out, nil
	}
	ids, err := ts.ListSSOProviderIdentities(ctx, domain.SSOMain)
	for _, i := range ids {
		out = append(out, MainPerson{UserID: i.UserID, Email: i.Email, Since: i.CreatedAt, LastAt: i.LastLoginAt})
	}
	return out, err
}
