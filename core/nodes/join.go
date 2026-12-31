package nodes

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/store"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

const (
	tokenIDPrefix = "kjt"
	// How long a token that no longer works is remembered, so a machine that
	// tries it is told whether it was used, expired or revoked.
	tokenMemory = 30 * 24 * time.Hour
)

// joinDoc is a join token as saved: never the secret, only its hash.
type joinDoc struct {
	Hash      string    `json:"hash"`
	Name      string    `json:"name,omitempty"`    // the node gets this name
	Replace   string    `json:"replace,omitempty"` // it takes this node's place
	Via       string    `json:"via,omitempty"`     // the way its command uses
	Server    string    `json:"server,omitempty"`  // the address somebody named for TCP
	Role      string    `json:"role,omitempty"`    // what the machine will be for (D413)
	By        string    `json:"by,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
	UsedAt    time.Time `json:"usedAt,omitzero"`
	UsedKey   string    `json:"usedKey,omitempty"` // hash of the public key that used it
	UsedNode  string    `json:"usedNode,omitempty"`
	RevokedAt time.Time `json:"revokedAt,omitzero"`
	SignIn    bool      `json:"signIn,omitempty"`       // it signs the machine in to the tailnet
	Key       string    `json:"tailscaleKey,omitempty"` // the id of the key for that at Tailscale, never the key, until it is revoked
}

// JoinToken is a new or open join command.
type JoinToken struct {
	ID        string    `json:"id"`
	Token     string    `json:"token,omitempty" doc:"Shown once, when it is made."`
	Name      string    `json:"name,omitempty" doc:"The name the node will get."`
	Replace   string    `json:"replace,omitempty" doc:"The node whose place the machine takes."`
	Role      string    `json:"role,omitempty" enum:"services_and_builds,services,builds" doc:"What the machine will be for. Missing for one that takes a node's place: it is for what that node was for."`
	Via       string    `json:"via" enum:"tcp,http,tailscale" doc:"The way it was made for. Its token works for all."`
	Servers   []string  `json:"servers" nullable:"false" doc:"The addresses the node dials that way, in order."`
	ExpiresAt time.Time `json:"expiresAt"`
	NodeID    string    `json:"nodeId,omitempty" doc:"The node that used it."`
	Blocked   *Blocked  `json:"blocked,omitempty" doc:"A machine ran it, and TCP or Tailscale does not get through."`

	SignIn        bool   `json:"signIn,omitempty" doc:"Its command for tailscale signs the machine in to the tailnet, with a key that works once and no longer than the command."`
	SignInProblem string `json:"signInProblem,omitempty" doc:"Why it does not, though that was asked for, and the fix. The command works without: the machine signs in with a link."`

	Ways []Way `json:"-"` // with the address somebody named; only when it is made

	SignInKey   string `json:"-"` // secret, for the command alone; only when it is made
	LoginServer string `json:"-"` // who runs the tailnet when that is not Tailscale; only when it is made
}

// NewToken is what a join command is made for.
type NewToken struct {
	Name, Replace string
	Role          string // "": RoleServices
	SignIn        bool   // for Tailscale: the command signs the machine in to the tailnet
	Via                  // Via "": the way this Kild prefers
}

// CreateToken makes a join token and opens the listener if it was closed.
func (s *Service) CreateToken(ctx context.Context, o NewToken) (*JoinToken, error) {
	name, replace, via, given := o.Name, o.Replace, o.Via.Via, ""
	if !Flag.On(s.cfg, config.Instance) {
		return nil, problem(403, "nodes_off", "Adding nodes is switched off", "The nodes feature is off for this Kild. Turn it on in Settings, Flags (kild config set "+Flag.Key+" true)")
	}
	if replace != "" {
		m, err := s.find(replace)
		if err != nil {
			return nil, err
		}
		if name != "" {
			return nil, problem(422, "invalid", "Not valid", "A machine that takes a node's place keeps that node's name. Leave the name out, and rename it later")
		}
		if o.Role != "" {
			return nil, problem(422, "invalid", "Not valid", "A machine that takes a node's place is for what that node was for. Leave the role out, and change it later")
		}
		replace = m.id
	} else {
		o.Role = cmp.Or(o.Role, RoleServices)
		if err := checkRole(o.Role); err != nil {
			return nil, err
		}
	}
	if name != "" {
		if err := checkName(name); err != nil {
			return nil, err
		}
		if s.nameTaken(name, "") {
			return nil, problem(409, "conflict", "Name taken", fmt.Sprintf("a node called %s exists. Pick another name, or make a command that takes its place (kild nodes add --replace %s)", name, name))
		}
	}
	if n, most := len(s.ids()), link.SetMaxNodes.Get(s.cfg, config.Instance); n >= most && replace == "" {
		return nil, problem(409, "too_many_nodes", "Too many nodes", fmt.Sprintf("this Kild has %d nodes, the most cluster.nodes.max allows. Remove one, or raise the setting", n))
	}
	if o.SignIn {
		if via != "" && via != link.ViaTailscale || o.Server != "" {
			return nil, problem(422, "invalid", "Not valid", "Only a command for Tailscale signs a machine in to the tailnet. Pick tailscale, or leave signIn out")
		}
		via = link.ViaTailscale
	}
	if o.Server != "" {
		if via == link.ViaHTTP {
			return nil, onlyTCP()
		}
		var err error
		if given, err = s.direct(ctx, o.Server); err != nil {
			return nil, err
		}
		via = link.ViaTCP
	}
	s.mu.Lock()
	never := s.tailnetAt.IsZero()
	s.mu.Unlock()
	if via == link.ViaTailscale || via == "" && never {
		s.readTailnet(ctx)
	} else if via == "" { // what is known does: a tailscaled that hangs holds up only the first command
		s.watchTailnet(ctx)
	}
	if via == "" {
		via = s.preferred(ctx)
	}
	if w := s.way(ctx, via, given); len(w.Servers) == 0 { // a command that cannot work is not handed out
		if w.Asks {
			return nil, s.addressNeeded(w, "kild nodes add")
		}
		return nil, wayClosed(w)
	}
	if given != "" && o.Keep {
		if err := s.keepAddress(ctx, given, "No command was made. Do not keep the address, and it is used for this machine alone"); err != nil {
			return nil, err
		}
	}
	a, err := s.ensureAuthority(ctx)
	if err != nil {
		return nil, err
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	id := domain.NewID(tokenIDPrefix)
	t := link.Token{RootHash: link.Hash(a.root.Raw), ID: strings.TrimPrefix(id, tokenIDPrefix+"_"), Secret: hex.EncodeToString(b[:])}
	doc := joinDoc{Hash: link.Hash([]byte(t.Secret)), Name: name, Replace: replace, Via: via, Server: given, Role: o.Role, By: store.Actor(ctx), ExpiresAt: s.now().Add(dur(s.cfg, link.SetJoinTTL)).UTC()}
	if err := putToken(ctx, s.st, id, &doc); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.tokens++
	if doc.ExpiresAt.After(s.tokensEnd) {
		s.tokensEnd = doc.ExpiresAt
	}
	s.mu.Unlock()
	s.syncListener(ctx)
	s.mu.Lock()
	broken := s.lisErr
	s.mu.Unlock()
	if via != link.ViaHTTP && broken != "" {
		_ = s.st.DeleteRecord(ctx, kindJoin, id)
		_ = s.countTokens(ctx)
		return nil, problem(409, "node_address_closed", "The node address could not be opened", broken)
	}
	ways := s.ways(ctx, given)
	if http := ways[1]; len(http.Servers) > 0 {
		s.look(http.Servers[0], true)
	}
	key, why := "", ""
	if o.SignIn { // last, so that no key is made for a command that nobody gets
		key, why, err = s.signIn(ctx, id, &doc)
	}
	s.audit(ctx, "node.join_token.create", id, name, map[string]any{"replaces": replace, "via": via, "role": o.Role, "expiresAt": doc.ExpiresAt, "signsIn": doc.SignIn})
	if err != nil {
		return nil, err
	}
	out := s.shown(ctx, id, &doc)
	out.Token, out.Ways, out.SignInKey, out.SignInProblem, out.LoginServer = t.String(), ways, key, why, s.loginServer()
	return out, nil
}

// shown is a join command as people see it, without its secret.
func (s *Service) shown(ctx context.Context, id string, d *joinDoc) *JoinToken {
	t := &JoinToken{ID: id, Name: d.Name, Replace: d.Replace, Role: d.Role, Via: cmp.Or(d.Via, link.ViaTCP), ExpiresAt: d.ExpiresAt, NodeID: d.UsedNode, SignIn: d.SignIn}
	t.Servers = s.way(ctx, t.Via, d.Server).Servers
	if d.open(s.now()) {
		t.Blocked = s.blockedAt(id)
	}
	return t
}

func (s *Service) ensureAuthority(ctx context.Context) (*authority, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	a, err := s.authority, s.notLoaded()
	s.mu.Unlock()
	if err != nil { // a new authority would cut off every node the old one let in
		return nil, err
	}
	if a != nil && s.now().Before(a.root.NotAfter) {
		return a, nil
	}
	a, err = createAuthority(ctx, s.st, s.now(), dur(s.cfg, link.SetRootLifetime))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.authority = a
	s.mu.Unlock()
	return a, nil
}

func putToken(ctx context.Context, ops store.Ops, id string, d *joinDoc) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return ops.PutRecord(ctx, &store.Record{Kind: kindJoin, ID: id, Scope: "instance", Data: data})
}

func (s *Service) eachToken(ctx context.Context, f func(id string, d *joinDoc) error) error {
	for after := ""; ; {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindJoin}, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, r := range l.Items {
			d := &joinDoc{}
			if err := json.Unmarshal(r.Data, d); err != nil {
				return err
			}
			if err := f(r.ID, d); err != nil {
				return err
			}
		}
		if after = l.Next; after == "" {
			return nil
		}
	}
}

func (d *joinDoc) open(now time.Time) bool {
	return d.UsedAt.IsZero() && d.RevokedAt.IsZero() && now.Before(d.ExpiresAt)
}

// Tokens lists the join commands that still work.
func (s *Service) Tokens(ctx context.Context) ([]JoinToken, error) {
	out := []JoinToken{}
	err := s.eachToken(ctx, func(id string, d *joinDoc) error {
		if d.open(s.now()) {
			out = append(out, *s.shown(ctx, id, d))
		}
		return nil
	})
	return out, err
}

// Token is one join command's progress: which node used it, if any.
func (s *Service) Token(ctx context.Context, id string) (*JoinToken, error) {
	d, err := getToken(ctx, s.st, id)
	if err != nil {
		return nil, err
	}
	return s.shown(ctx, id, d), nil
}

func getToken(ctx context.Context, ops store.Ops, id string) (*joinDoc, error) {
	r, err := ops.GetRecord(ctx, kindJoin, id)
	if err != nil {
		return nil, err
	}
	d := &joinDoc{}
	return d, json.Unmarshal(r.Data, d)
}

// RevokeToken makes a join command useless.
func (s *Service) RevokeToken(ctx context.Context, id string) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	d, err := getToken(ctx, s.st, id)
	if err != nil {
		return err
	}
	if !d.UsedAt.IsZero() {
		return problem(409, "conflict", "Already used", "A machine joined with this command. Remove the node instead")
	}
	if d.RevokedAt.IsZero() {
		d.RevokedAt = s.now().UTC()
		if err := putToken(ctx, s.st, id, d); err != nil {
			return err
		}
		s.audit(ctx, "node.join_token.revoke", id, d.Name, nil)
	}
	return s.countTokens(ctx)
}

// revokeFor ends the commands made to take a node's place, once it is gone.
func (s *Service) revokeFor(ctx context.Context, tx store.Ops, node string) error {
	var due []string
	docs := map[string]*joinDoc{}
	err := s.eachToken(ctx, func(id string, d *joinDoc) error {
		if d.Replace == node && d.open(s.now()) {
			due, docs[id] = append(due, id), d
		}
		return nil
	})
	for _, id := range due {
		docs[id].RevokedAt = s.now().UTC()
		err = errors.Join(err, putToken(ctx, tx, id, docs[id]))
	}
	return err
}

// countTokens reads how many commands still work.
func (s *Service) countTokens(ctx context.Context) error {
	n, end, open, keys := 0, time.Time{}, map[string]bool{}, map[string]*signKey{}
	err := s.eachToken(ctx, func(id string, d *joinDoc) error {
		if d.Key != "" && s.now().Before(d.ExpiresAt) {
			keys[id] = &signKey{id: d.Key, ends: d.ExpiresAt, over: !d.open(s.now())}
		}
		if d.open(s.now()) {
			n++
			open[id] = true
			if d.ExpiresAt.After(end) {
				end = d.ExpiresAt
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.tokens, s.tokensEnd = n, end
	for id, k := range keys {
		if old := s.keys[id]; old != nil {
			old.over = old.over || k.over
			continue
		}
		s.keys[id] = k
	}
	maps.DeleteFunc(s.asking, func(id string, _ *Blocked) bool { return !open[id] })
	s.mu.Unlock()
	return nil
}

func (s *Service) pruneTokens(ctx context.Context) error {
	if _, err := s.st.PruneRecords(ctx, kindJoin, s.now().Add(-tokenMemory)); err != nil {
		return err
	}
	return s.countTokens(ctx)
}

// ---- what a machine may call ----

// addrOf is the address in host:port, the zero one when there is none.
func addrOf(hostport string) netip.Addr {
	ap, _ := netip.ParseAddrPort(hostport)
	return ap.Addr()
}

type callerKey struct{}

// caller is the machine on the other end of a request.
type caller struct {
	addr  netip.Addr
	certs []*x509.Certificate
	https bool   // it came through the dashboard's address, and addr is what the proxies say
	at    string // this server's address where it came in, "" with https
}

// shared: everybody who comes through the same proxy has this address.
func (c caller) shared() bool { return c.https && !Public(c.addr.String()) }

func callerOf(ctx context.Context) caller { c, _ := ctx.Value(callerKey{}).(caller); return c }

// key is what one machine's failures count against: its address, for IPv6 its
// /64, since a machine picks its own addresses inside that.
func (c caller) key() gate.BucketKey { return addressKey(c.addr) }

func addressKey(a netip.Addr) gate.BucketKey {
	a = a.Unmap()
	if a.Is6() {
		if p, err := a.Prefix(64); err == nil {
			return gate.KeyOf(p.String())
		}
	}
	return gate.KeyOf(a.String())
}

func (s *Service) refusal(code, message, fix string) *nodev1.Refusal {
	return &nodev1.Refusal{Code: code, Message: message, Fix: fix, ServerTimeMs: s.now().UnixMilli()}
}

func refuse(r *nodev1.Refusal) error {
	code := connect.CodePermissionDenied
	switch r.Code {
	case "too_many_attempts":
		code = connect.CodeResourceExhausted
	case "invalid":
		code = connect.CodeInvalidArgument
	case "already_node", "name_taken", "too_many_nodes", "joining_off":
		code = connect.CodeFailedPrecondition
	}
	e := connect.NewError(code, &link.Refused{Refusal: r})
	if d, err := connect.NewErrorDetail(r); err == nil {
		e.AddDetail(d)
	}
	return e
}

type rpc struct{ s *Service }

const newCommand = "Get a new command on the server from Settings, Nodes, Add a node (or: kild nodes add)"

// Join trades a token for a certificate. Everything that needs the token to be
// right is checked before anything is said about this Kild's nodes.
func (h rpc) Join(ctx context.Context, req *connect.Request[nodev1.JoinRequest]) (*connect.Response[nodev1.JoinResponse], error) {
	s, who := h.s, callerOf(ctx)
	var res *nodev1.JoinResponse
	err := s.withToken(ctx, who, Clean(req.Msg.GetFacts().GetHostname(), 64), func(ctx context.Context) (ref *nodev1.Refusal, err error) {
		csr, err := readRequest(req.Msg.Csr)
		if err != nil {
			return s.refusal("invalid", err.Error(), "Install the same Kild version as the server's ("+s.o.Version+") and try again"), nil
		}
		res, ref, err = s.join(ctx, who, req.Msg, csr)
		return ref, err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// withToken runs f, which refuses what does not hold a good join token, within the
// limits that everybody has who shows one: wrong ones are counted, recorded and
// answered late.
func (s *Service) withToken(ctx context.Context, who caller, host string, f func(context.Context) (*nodev1.Refusal, error)) error {
	attempts := link.SetJoinAttempts.Get(s.cfg, config.Instance)
	every := time.Hour / time.Duration(attempts)
	v := s.fails.Peek(who.key(), every, attempts, s.now())
	late := s.refusal("too_many_attempts", fmt.Sprintf("%d joins from your address were refused, so it has to wait %s", attempts, v.Wait.Round(time.Second)),
		"Wait, then use a new command from Settings, Nodes. An admin can raise cluster.join.max_attempts")
	late.RetryAfterMs = v.Wait.Milliseconds()
	if !v.Allowed && !who.https {
		return refuse(late)
	}
	if !Flag.On(s.cfg, config.Instance) {
		return refuse(s.refusal("joining_off", "adding nodes is switched off on this Kild", "An admin can turn on the nodes flag in Settings, Flags"))
	}
	// A caller that hangs up at once is counted and recorded like any other.
	ref, err := f(context.WithoutCancel(ctx))
	if err != nil {
		s.log.Error("a machine with a join token", "address", who.addr, "err", err)
		return connect.NewError(connect.CodeInternal, errors.New("the server could not read or save what it needs. Its log says why (journalctl -u kild -n 50); the command still works, so try again"))
	}
	if ref == nil {
		return nil
	}
	if strings.HasPrefix(ref.Code, "token_") {
		if !v.Allowed { // others behind the same proxy used the attempts up, which must not keep out who has a good token
			s.waitToRefuse(ctx)
			return refuse(late)
		}
		s.joinFailed(ctx, who, host, ref, every, attempts)
	}
	return refuse(ref)
}

// joinFailed counts, records and slows a refused token.
func (s *Service) joinFailed(ctx context.Context, who caller, host string, ref *nodev1.Refusal, every time.Duration, attempts int) {
	now := s.now()
	s.fails.Take(who.key(), every, attempts, now, 0)
	last := !s.fails.Peek(who.key(), every, attempts, now).Allowed
	// Many addresses together must not flood the audit log either.
	if v := s.fails.Take(gate.KeyOf("audit"), every/20, attempts*20, now, 0); v.Allowed {
		s.audit(context.WithoutCancel(ctx), "node.join.refused", "", host, map[string]any{"address": who.addr.String(), "reason": ref.Code, "blocked": last})
	}
	s.log.Warn("refused a machine that tried to join", "address", who.addr, "reason", ref.Code, "blocked", last)
	s.waitToRefuse(ctx)
}

func (s *Service) waitToRefuse(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(dur(s.cfg, link.SetJoinDelay)):
	}
}

func (s *Service) join(ctx context.Context, who caller, m *nodev1.JoinRequest, csr *x509.CertificateRequest) (*nodev1.JoinResponse, *nodev1.Refusal, error) {
	s.wmu.Lock() // one join at a time: of two machines with one token, one wins
	defer s.wmu.Unlock()
	id, d, ref, err := s.heldToken(ctx, m.TokenId, m.Secret)
	if ref != nil || err != nil {
		return nil, ref, err
	}
	s.mu.Lock()
	a := s.authority
	s.mu.Unlock()
	now := s.now()
	key := link.Hash(csr.RawSubjectPublicKeyInfo)
	again := !d.UsedAt.IsZero() && d.UsedKey == key && s.waitsFor(d.UsedNode, key) // our answer got lost: the same machine asks once more
	if ref := s.over(d, again); ref != nil {
		return nil, ref, nil
	}

	facts := FactsOf(m.Facts)
	node, ref := s.placeFor(who, m, d, facts, again, a)
	if ref != nil {
		return nil, ref, nil
	}
	var rec record
	takes := node != "" // an existing node's place, id and name
	if takes {
		s.mu.Lock()
		mem := s.members[node]
		if mem != nil {
			rec = mem.rec
		}
		s.mu.Unlock()
		if mem == nil {
			return nil, s.refusal("token_revoked", "the node this command was made for has been removed", newCommand), nil
		}
	} else {
		node = domain.NewID(IDPrefix)
		rec = record{Name: d.Name, Role: d.Role}
		if rec.Name == "" {
			rec.Name = s.freeName(facts.Hostname)
		}
	}
	der, serial, err := a.issueNode(node, csr, rec.floor(), now, dur(s.cfg, link.SetCertLifetime))
	if err != nil {
		return nil, nil, err
	}
	rec.Took = rec.Took || takes && !again && !rec.ConnectedAt.IsZero()
	rec.Facts, rec.Address, rec.At, rec.HTTPS, rec.Direct = facts, who.addr.Unmap().String(), who.at, who.https, cmp.Or(d.Server, rec.Direct)
	rec.Tailscale = m.Via == link.ViaTailscale && !who.https
	rec.Serial, rec.Issued, rec.Proven, rec.Refused = serial.Text(16), serial.Text(16), false, nil // the machine turned away as a copy may be the one that was put in its place
	rec.Expires = now.Add(dur(s.cfg, link.SetCertLifetime)).UTC()
	rec.JoinedAt = now.UTC()
	rec.ConnectedAt = time.Time{}
	rec.Key = key
	used := *d
	if !again {
		used.UsedAt, used.UsedKey, used.UsedNode = now.UTC(), key, node
	}
	// The token is spent in the same transaction that makes the node.
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if err := putToken(ctx, tx, id, &used); err != nil {
			return err
		}
		return putNode(ctx, tx, node, &rec)
	})
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	mem := s.members[node]
	if mem == nil {
		mem = &member{id: node}
		s.members[node] = mem
	}
	if !again {
		s.tokens = max(0, s.tokens-1)
	}
	delete(s.asking, id)
	if k := s.keys[id]; k != nil {
		k.over = true // it signed this machine in, or was not needed
	}
	mem.rec, mem.twin, mem.rotate = rec, "", false
	old := mem.cut() // the machine that was this node loses its connections now
	mem.builds = nil
	mem.boot, mem.usage, mem.checks, mem.checkedAt, mem.problem, mem.updateErr = "", nil, nil, time.Time{}, "", ""
	mem.blocked, mem.wish = nil, nil
	s.mu.Unlock()
	for _, end := range old {
		go end() // it says goodbye, and a machine that does not listen takes seconds
	}
	s.audit(ctx, "node.join", node, rec.Name, map[string]any{"address": rec.Address, "hostname": facts.Hostname, "role": rec.role(), "by": d.By, "again": again, "replaced": d.Replace != "" || m.Replace})
	s.log.Info("a machine joined", "node", node, "name", rec.Name, "address", rec.Address)
	s.changed(node)
	return &nodev1.JoinResponse{NodeId: node, Name: rec.Name, Certificate: der, ServerAddresses: s.told(&rec, false)}, nil, nil // the others come with the welcome, to an agent that says it knows both ways
}

// heldToken finds a join token by what a machine shows of it. Nothing about the
// token is said to one that does not hold it.
func (s *Service) heldToken(ctx context.Context, token, secret string) (id string, d *joinDoc, ref *nodev1.Refusal, err error) {
	unknown := s.refusal("token_unknown", "this server does not know the join token: it was deleted, or belongs to another Kild", newCommand)
	s.mu.Lock()
	none := s.authority == nil
	s.mu.Unlock()
	if none || len(token) > 64 {
		return "", nil, unknown, nil
	}
	id = tokenIDPrefix + "_" + token
	d, err = getToken(ctx, s.st, id)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil, unknown, nil
	}
	if err != nil {
		return "", nil, nil, err
	}
	if secret == "" || d.Hash == "" || subtle.ConstantTimeCompare([]byte(link.Hash([]byte(secret))), []byte(d.Hash)) != 1 {
		return "", nil, unknown, nil
	}
	return id, d, nil, nil
}

// over says why a join token does not work any more, nil while it does. again: the
// machine that used it asks once more.
func (s *Service) over(d *joinDoc, again bool) *nodev1.Refusal {
	switch now := s.now(); {
	case !d.RevokedAt.IsZero():
		return s.refusal("token_revoked", "this join token was revoked at "+stamp(d.RevokedAt), newCommand)
	case !d.UsedAt.IsZero() && !again:
		return s.refusal("token_used", "this join token was already used at "+stamp(d.UsedAt)+"; each works for one machine", newCommand)
	case !again && !now.Before(d.ExpiresAt), again && now.Sub(d.UsedAt) > dur(s.cfg, link.SetJoinTTL):
		return s.refusal("token_expired", "this join token expired at "+stamp(d.ExpiresAt), newCommand)
	}
	return nil
}

// waitsFor: the node was given to the machine with this key, which has not
// connected yet. Once it has, or another took its place, its token is spent for good.
func (s *Service) waitsFor(node, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.members[node]
	return m != nil && m.rec.Key == key && m.rec.ConnectedAt.IsZero()
}

// placeFor decides which node a machine with a good token becomes: "" for a new
// one. The machine id it sends is only a hint (images copied to many machines
// share it), so it can ask a question here but never take a node over.
func (s *Service) placeFor(who caller, m *nodev1.JoinRequest, d *joinDoc, f Facts, again bool, a *authority) (string, *nodev1.Refusal) {
	if again {
		return d.UsedNode, nil
	}
	if d.Replace != "" { // an admin said which one
		return d.Replace, nil
	}
	if m.Replace {
		if id, serial, _, err := a.identify(who.certs, s.now()); err == nil {
			s.mu.Lock()
			mem := s.members[id]
			s.mu.Unlock()
			if mem != nil && serial.Cmp(mem.rec.serial()) >= 0 { // it holds that node's own key
				s.mu.Lock()
				name, taken := mem.rec.Name, s.connected(mem) || len(mem.rec.Refused) > 0
				s.mu.Unlock()
				if taken { // so does a copy of its disk, and that one must not push the real machine out
					return "", s.refusal("replace_refused", "node "+name+" is connected, or two machines claimed to be it, so the server cannot tell this machine from a copy of its disk",
						"If this is the node's own machine, make a command that takes its place on the server: kild nodes add --replace "+name+". If it is a copy, run sudo kild agent leave here, then this command again without --replace")
				}
				return id, nil
			}
		}
	}
	if !m.Separate && f.Machine != "" {
		if f.Machine == s.o.Machine(link.Hash(a.root.Raw)) {
			return "", s.refusal("already_node", "this is the server's own machine, which is the first node already",
				"Run the command on another machine. If this one only shares its machine id with the server (both copied from one image), add --separate")
		}
		s.mu.Lock()
		var same *member
		for _, mem := range s.members {
			if mem.rec.Facts.Machine == f.Machine && (same == nil || mem.rec.ConnectedAt.IsZero()) {
				same = mem
			}
		}
		s.mu.Unlock()
		half := same != nil && same.rec.ConnectedAt.IsZero() && !same.rec.Took && (d.Name == "" || d.Name == same.rec.Name)
		switch {
		case same == nil:
		case half && (m.Replace || s.now().Sub(same.rec.JoinedAt) >= dur(s.cfg, link.SetJoinReclaim)): // it died between the certificate and the first connection
			return same.id, nil
		case half: // machines from one image can share a machine id, and the other one may be about to connect
			return "", s.refusal("already_node", "a machine with this one's machine id joined as node "+same.rec.Name+" a moment ago and has not connected yet",
				"If that was this machine, add --replace. If it is another one copied from the same image, add --separate")
		case m.Replace:
			return "", s.refusal("replace_refused", "this machine looks like node "+same.rec.Name+", but no longer has that node's key, so the server cannot tell it from a copy",
				"On the server, make a command that takes its place: kild nodes add --replace "+same.rec.Name+". To join as another node instead, add --separate")
		default: // an agent that still has its key says so itself, so this machine lost it, or never had it
			return "", s.refusal("already_node", "this machine is already node "+same.rec.Name,
				"To join it again in the same place, make a command for that on the server: kild nodes add --replace "+same.rec.Name+". If it is another machine copied from the same image, add --separate")
		}
	}
	if d.Name != "" && s.nameTaken(d.Name, "") {
		return "", s.refusal("name_taken", "another node took the name "+d.Name+" since the command was made", newCommand)
	}
	if n, most := len(s.ids()), link.SetMaxNodes.Get(s.cfg, config.Instance); n >= most {
		return "", s.refusal("too_many_nodes", fmt.Sprintf("this Kild has %d nodes, the most it allows", n), "Remove one, or raise cluster.nodes.max on the server")
	}
	return "", nil
}

// Renew trades a certificate, also one that ran out not too long ago, for the
// next. The old one works until the first tunnel opened with the new one, so a
// crash between the two loses nothing.
func (h rpc) Renew(ctx context.Context, req *connect.Request[nodev1.RenewRequest]) (*connect.Response[nodev1.RenewResponse], error) {
	s := h.s
	csr, err := readRequest(req.Msg.Csr)
	if err != nil {
		return nil, refuse(s.refusal("invalid", err.Error(), "Install the same Kild version as the server's and restart the agent"))
	}
	s.wmu.Lock() // or a renewal could overtake the machine that takes this one's place
	defer s.wmu.Unlock()
	who := callerOf(ctx)
	a, mem, _, ref := s.authenticate(ctx, who, dur(s.cfg, link.SetExpiredGrace))
	if ref != nil {
		return nil, refuse(ref)
	}
	s.mu.Lock()
	floor, name, there, connected, boot := mem.rec.floor(), mem.rec.Name, "", false, Clean(req.Msg.BootId, 64)
	for _, t := range mem.conns {
		if t.boot == boot {
			connected = connected || t.live()
		} else if t.live() {
			there = t.addr
		}
	}
	copied := there != "" || slices.Contains(mem.rec.Refused, boot)
	if from := who.addr.Unmap().String(); there != "" {
		mem.rotate = true
		if from != there { // from the same address it can be the machine itself, just restarted
			mem.twin, mem.twinAt = twins(there, from), s.now()
		}
		s.log.Warn("refused a certificate to a second machine that claims to be a node", "node", mem.id, "address", from, "connected", there)
	}
	s.mu.Unlock()
	if copied { // or the copy could be the one with the newer certificate
		return nil, refuse(s.duplicate(name, there))
	}
	var der []byte
	err = s.updateLocked(ctx, mem.id, func(rec *record) error {
		d, serial, err := a.issueNode(mem.id, csr, floor, s.now(), dur(s.cfg, link.SetCertLifetime))
		if err != nil {
			return err
		}
		der, rec.Issued, rec.Proven = d, serial.Text(16), connected
		return nil
	})
	if err != nil {
		s.log.Error("renewing a node's certificate", "node", mem.id, "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("the server could not save the new certificate. Its log says why (journalctl -u kild -n 50); the agent tries again by itself"))
	}
	return connect.NewResponse(&nodev1.RenewResponse{Certificate: der}), nil
}

// authenticate finds the node behind a request, or why there is none.
func (s *Service) authenticate(ctx context.Context, who caller, grace time.Duration) (*authority, *member, *x509.Certificate, *nodev1.Refusal) {
	s.mu.Lock()
	a := s.authority
	s.mu.Unlock()
	if a == nil {
		return nil, nil, nil, s.refusal("certificate_invalid", "this server has no nodes", newCommand)
	}
	id, serial, expired, err := a.identify(who.certs, s.now())
	if err != nil {
		return nil, nil, nil, s.refusal("certificate_invalid", err.Error(), "Join again with a new command from Settings, Nodes: kild agent join <token> --server <address> --replace")
	}
	s.mu.Lock()
	mem := s.members[id]
	s.mu.Unlock()
	if mem == nil {
		if _, err := s.st.GetRecord(ctx, kindRemoved, id); err == nil {
			return nil, nil, nil, s.refusal("removed", "this node was removed from the server",
				"What runs on this machine was left alone. To clean it up: sudo kild agent leave. To use it again: a new command from Settings, Nodes")
		}
		// Not in the database and never removed: an older backup was restored. The node keeps asking.
		return nil, nil, nil, s.refusal("unknown_node", "the server does not know this node; it may have been restored from an older backup",
			"Restore a newer backup on the server, or join again with a new command from Settings, Nodes, with --replace")
	}
	s.mu.Lock()
	current := mem.rec.serial()
	s.mu.Unlock()
	if serial.Cmp(current) < 0 {
		s.mu.Lock()
		mem.twinAt = s.now() // the copy, if there was one, is still trying
		s.mu.Unlock()
		return nil, nil, nil, s.replaced(id)
	}
	if expired > grace {
		return nil, nil, nil, s.refusal("certificate_expired", fmt.Sprintf("this node's certificate ran out %s ago", age(expired)),
			"Join again: on the server run kild nodes add --replace "+s.Name(id)+" and use its command here. cluster.cert.expired_grace sets how long a node may be off")
	}
	return a, mem, who.certs[0], nil
}

// FactsOf is what a machine said about itself, made safe to keep and show.
func FactsOf(f *nodev1.NodeFacts) Facts {
	out := Facts{Hostname: Clean(f.GetHostname(), 64), Version: Clean(f.GetVersion(), 64), OS: Clean(f.GetOs(), 80), Kernel: Clean(f.GetKernel(), 80)}
	switch a := f.GetArch(); a {
	case "amd64", "arm64", "riscv64":
		out.Arch = a
	}
	if m := f.GetMachine(); len(m) == 64 {
		out.Machine = Clean(m, 64)
	}
	for _, a := range f.GetAddresses() {
		if ip := net.ParseIP(a); ip != nil && len(out.Addresses) < 16 {
			out.Addresses = append(out.Addresses, ip.String())
		}
	}
	return out
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") + " UTC" }

// age is a duration as people say it.
func age(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	case d >= 2*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	case d >= 2*time.Minute:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	}
	return fmt.Sprintf("%d seconds", int(d.Seconds()))
}

var errReplaced = errors.New("another machine took this node's place")

func (s *Service) replaced(id string) *nodev1.Refusal {
	return s.refusal("certificate_replaced", "this machine shows an older certificate of node "+s.Name(id)+": it was restored from a backup, or another machine is that node now",
		"On the server, make a command that takes its place: kild nodes add --replace "+s.Name(id))
}
