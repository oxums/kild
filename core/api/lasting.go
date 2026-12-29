package api

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/live"
)

// Sessions that came through the main instance (D388, core/auth/main.go): what they may not do before this
// instance's own password was entered, and how what they have open ends with them.

// lastingOps are the operations that hand out something which opens this Kild after the session is over,
// go on acting as the person then, give an account or a machine rights here, change how people get in, or
// open what a person keeps outside of this Kild. Whoever has taken over the main instance would use one of
// them to stay. Settings are checked in settingTarget, a dev box that is there in sandboxAccess, a project
// file's automations in iacAutomations, and the two that are not Huma operations where they are handled.
//
// TestNoLastingAccess goes through every operation there is: one that looks like it belongs here and is
// neither here nor on that test's list of harmless ones fails it.
var lastingOps = map[string]bool{
	// credentials for Kild itself
	"create-token": true, "rotate-token": true, "approve-device-authorization": true, "create-token-trust": true, "update-token-trust": true,
	"set-ssh-keys": true, "create-terminal-share": true, "create-connect-session": true, "create-connect-peer": true, "create-tool-cache-token": true,
	"get-peer-token": true, // opens another Kild
	// acts as the person when their session is over
	"create-automation": true, "update-automation": true, "automation-incoming-secret": true, "schedule-changes": true,
	"create-my-notification-channel": true, "update-my-notification-channel": true, // tell it what happens in all their projects
	// theirs outside of Kild: a dev box is their own machine, with their sign-ins and the key to their git token in it
	"create-devbox": true, "start-devbox": true, "rebuild-devbox": true, "set-git-credential": true, "set-ai-provider-key": true,
	// people and machines
	"create-invite": true, "create-user": true, "create-password-link": true, "update-team-user": true, "set-workspace-member": true, "set-project-member": true,
	"confirm-chat-link": true, "create-node-join-token": true, "set-node-role": true, // a machine that builds sees source code and secrets
	// how people get in
	"create-sso-provider": true, "update-sso-provider": true, "set-sso-policy": true, "unlink-my-identity": true,
	"configure-component": true, // GitHub sign-in believes the App that a component's settings name
	"set-main-instance":   true, "switch-off-main-instance": true, "cut-off-main-instance": true,
	"set-sign-in-for-others": true, "offer-sign-in": true, "set-sign-in-people": true, "rotate-sign-in-key": true,
}

// lastingFirst is a middleware of every operation: it answers 403 confirm_password instead of running one
// of lastingOps for a session that came through the main instance and has not confirmed.
func (s *Server) lastingFirst(ctx huma.Context, next func(huma.Context)) {
	if lastingOps[ctx.Operation().OperationID] {
		_, w := humago.Unwrap(ctx)
		if !s.mayLast(ctx.Context(), w) {
			return
		}
	}
	next(ctx)
}

// mayLast is lastingFirst for a plain handler. false: it has answered.
func (s *Server) mayLast(ctx context.Context, w http.ResponseWriter) bool {
	p := principalFrom(ctx)
	if p == nil {
		return true // whoever needs somebody says so itself
	}
	err := s.Auth.Lasting(p)
	if err == nil {
		return true
	}
	writeErr(w, s.fail(err))
	return false
}

// bell wakes whoever waits, as often as it is rung.
type bell struct {
	mu sync.Mutex
	ch chan struct{}
}

func (b *bell) wait() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch == nil {
		b.ch = make(chan struct{})
	}
	return b.ch
}

func (b *bell) ring() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch != nil {
		close(b.ch)
		b.ch = nil
	}
}

// sessionsEnded runs after sessions of somebody else ended: whatever they have open here looks now whether
// it may go on, and not at its next turn.
func (s *Server) sessionsEnded() {
	s.sessionOver.ring() // requests that still run (whileSignedIn)
	s.Hub.Recheck()
	s.termShares.Kick()
	s.connectService().Kick()
}

// whileSignedIn gives a request in a session, or of somebody who came through the main instance, a context that
// ends with what let them in. Most requests are over long before; an open web terminal, a log stream or a tunnel
// would go on after the main instance was cut off, or the person had set a new password. over is sessionOver
// from before the session was looked up, so nothing falls between the two. The ticker is for sessions that run
// out, or that the person ended themselves; a cut-off on the server's host leaves a job that rings (sso.JobCutOff).
func (s *Server) whileSignedIn(ctx context.Context, p *auth.Principal, over <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		var tick <-chan time.Time
		if every := live.SetAuthRecheck.Get(s.cfg, config.Instance); every > 0 {
			t := time.NewTicker(every)
			defer t.Stop()
			tick = t.C
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-over:
				over = s.sessionOver.wait()
			case <-tick:
			}
			if err := s.Auth.Revalidate(ctx, p); errors.Is(err, auth.ErrUnauthenticated) || errors.Is(err, auth.ErrDisabled) {
				cancel()
				return
			}
		}
	}()
	return ctx, cancel
}
