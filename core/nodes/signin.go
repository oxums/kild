package nodes

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tailscale"
)

// A command for Tailscale can sign its machine in to the tailnet, with a key that Kild has
// Tailscale make for it (D464): only when somebody asked for that command, for one machine,
// for the tag of nodes, and until the command ends at most. The key is in that one answer
// and nowhere else here. What is kept is its id, which opens nothing, to revoke it once the
// command is over.

// SignInHelp says which credentials make such keys, for every error about them.
const SignInHelp = "Give the OAuth client in Kild's component Tailscale the scope auth_keys, with a tag that owns the one of new nodes (cluster.tailscale.tag): https://login.tailscale.com/admin/settings/trust-credentials"

const nobodyKnows = "Kild could not read who runs this server's tailnet (tailscale debug prefs)"

// signKey is the key of a command, by its id at Tailscale.
type signKey struct {
	id    string
	ends  time.Time // by itself, by this machine's clock
	over  bool      // the command is: nobody needs the key any more
	tried time.Time
}

// canSignIn: Kild can have keys made. With a tailnet that Tailscale does not run, theirs
// would sign a machine in to another one. Callers hold mu.
func (s *Service) canSignIn() bool {
	return s.tailnet.state == stateUp && s.tailnet.known && s.tailnet.theirs == "" && s.o.TailscaleAPI() != nil
}

// loginServer is where a machine signs in to a tailnet that Tailscale does not run, for a
// command in a root shell, "" for Tailscale's own.
func (s *Service) loginServer() string {
	s.mu.Lock()
	theirs := s.tailnet.theirs
	s.mu.Unlock()
	u, err := url.Parse(theirs)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || !plainURL.MatchString(theirs) {
		return ""
	}
	return theirs
}

var plainURL = regexp.MustCompile(`^https?://[A-Za-z0-9.:\[\]/_-]{1,300}$`)

// signIn has a key made for a command that was saved already. without says why there is
// none, in one line: the command works without one all the same. An error: the command
// was revoked while Tailscale was asked.
func (s *Service) signIn(ctx context.Context, id string, d *joinDoc) (key, without string, err error) {
	s.mu.Lock()
	can, unknown := s.canSignIn(), s.tailnet.state == stateUp && !s.tailnet.known
	s.mu.Unlock()
	switch {
	case unknown:
		return "", nobodyKnows + ", so it had no key made for it. Update Tailscale on this server, then try again", nil
	case !can:
		return "", "Kild has no access to Tailscale's API that makes keys. " + SignInHelp, nil
	}
	said := func(err error) string {
		var p *tailscale.Problem
		if errors.As(err, &p) {
			q := *p
			if q.Command = ""; q.Code == "api" || q.Code == "credentials" {
				q.Fix = SignInHelp
			}
			err = &q
		}
		return strings.TrimRight(Clean(err.Error(), 900), ". ")
	}
	ctx = context.WithoutCancel(ctx) // a key whose id nobody noted could not be revoked
	api := s.o.TailscaleAPI()
	k, err := api.NewKey(ctx, []string{link.SetTailscaleTag.Get(s.cfg, config.Instance)}, d.ExpiresAt.Sub(s.now()), "kild node "+strings.ReplaceAll(id, "_", "-"))
	if err != nil {
		return "", said(err), nil
	}
	s.wmu.Lock()
	now, err := getToken(ctx, s.st, id) // Tailscale took a while, and somebody may have revoked it
	over := errors.Is(err, store.ErrNotFound) || err == nil && !now.open(s.now())
	if err == nil {
		now.SignIn, now.Key = !over, k.ID
		if err = putToken(ctx, s.st, id, now); err == nil && !over {
			*d = *now
		}
	}
	s.mu.Lock()
	s.keys[id] = &signKey{id: k.ID, ends: d.ExpiresAt, over: over || err != nil} // endKeys revokes it then, until that works
	s.mu.Unlock()
	s.wmu.Unlock()
	switch {
	case over:
		return "", "", problem(409, "conflict", "The command was revoked", "Somebody revoked this command while Tailscale made its key. Nobody was given the key. Make a new command")
	case err != nil:
		return "", said(err), nil
	}
	return k.Key, "", nil
}

// endKeys revokes the keys of commands that are over: a machine used the command, with the
// key or without, or somebody revoked it. One whose time is up has ended by itself.
func (s *Service) endKeys(ctx context.Context) {
	type due struct {
		token, key string
		first      bool
	}
	var list []due
	now, again := s.now(), dur(s.cfg, link.SetTailscaleRefresh)
	s.mu.Lock()
	for id, k := range s.keys {
		switch {
		case !now.Before(k.ends):
			delete(s.keys, id)
		case k.over && now.Sub(k.tried) >= again:
			list = append(list, due{id, k.id, k.tried.IsZero()})
			k.tried = now
		}
	}
	s.mu.Unlock()
	for _, x := range list {
		go s.endKey(ctx, x.token, x.key, x.first)
	}
}

// endKey revokes one. Only the first time that fails is worth a line in the log.
func (s *Service) endKey(ctx context.Context, token, key string, first bool) {
	err := errors.New("no access to Tailscale's API any more")
	if api := s.o.TailscaleAPI(); api != nil {
		err = api.RevokeKey(ctx, key)
	}
	if err != nil {
		if first && ctx.Err() == nil {
			s.log.Warn("the Tailscale key of a join command that is over could not be revoked; it works for one machine and ends by itself with the command", "command", token, "key", key, "err", err)
		}
		return
	}
	s.wmu.Lock()
	if d, err := getToken(ctx, s.st, token); err == nil {
		d.Key = ""
		_ = putToken(ctx, s.st, token, d) // else it is revoked once more after a restart
	}
	s.wmu.Unlock()
	s.mu.Lock()
	delete(s.keys, token)
	s.mu.Unlock()
}
