package chatops

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/store"
	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
)

// A deployment is one message per subscribed channel, edited in place from
// started to its end (as the single pull request comment is), for channels
// whose subscription has chatDeployments on.

// onCommit queues deployment events; it never blocks a commit.
func (s *Service) onCommit(c store.Commit) {
	for _, e := range c.Events {
		if e.Kind != "deployment.created" && e.Kind != "deployment.state" && e.Kind != "deployment.updated" {
			continue
		}
		select {
		case s.deploys <- e:
		default:
			s.Log.Warn("chat: deployment events are backing up; one was skipped", "deployment", e.SubjectID)
		}
	}
}

func (s *Service) followDeploys(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-s.deploys:
			if s.on() {
				s.deploymentChanged(ctx, e)
			}
		}
	}
}

// deploymentChanged posts or edits the deployment's message in every subscribed channel.
func (s *Service) deploymentChanged(ctx context.Context, ev domain.Event) {
	envID, ok := strings.CutPrefix(ev.Topic, "env.")
	if !ok || strings.Contains(envID, ".") {
		return
	}
	var d domain.Deployment
	if json.Unmarshal(ev.Payload, &d) != nil || d.ID == "" {
		return
	}
	if d.State == domain.DeployQueued && ev.Kind == "deployment.state" || d.State == domain.DeployDraining || d.State == domain.DeploySkipped {
		return // not worth an edit
	}
	updated := ev.Kind == "deployment.updated" // the same state, another message: an app that starts to listen, or stops
	if updated && d.State != domain.DeployActive {
		return
	}
	if s.Subs == nil {
		return
	}
	chans, err := s.Subs.ChatChannels(ctx)
	if err != nil {
		s.Log.Warn("chat: reading subscriptions", "err", err)
		return
	}
	t := s.targetOf(ctx, envID, d.ResourceID)
	if t == nil {
		return
	}
	var msg *chatv1.Message
	for _, ch := range chans {
		if ch.Scope != "project" || ch.ScopeID != t.project.ID || !ch.Enabled || !ch.ChatDeployments ||
			len(ch.EnvironmentIDs) > 0 && !slices.Contains(ch.EnvironmentIDs, envID) {
			continue
		}
		at := key(ch.ChatInstance, ch.ChatChannel, d.ID)
		if updated && s.messageID(ctx, at) == "" {
			continue // it brings the message up to date, it is no reason to post one
		}
		if msg == nil {
			msg = s.fit(ctx, ch.ChatInstance, s.deploymentMessage(ctx, t, &d))
		}
		p := &post{instance: ch.ChatInstance, channel: ch.ChatChannel, collapse: "dep:" + d.ID,
			upsert: at, msg: msg}
		if _, err := s.enqueue(ctx, p, false); err != nil {
			s.Log.Warn("chat: queueing a deployment message", "channel", ch.ChatChannel, "err", err)
		}
	}
}

var stateWords = map[domain.DeploymentState]struct{ word, severity string }{
	domain.DeployQueued:    {"queued", "info"},
	domain.DeployWaiting:   {"waiting", "warning"},
	domain.DeployBuilding:  {"building", "info"},
	domain.DeployDeploying: {"deploying", "info"},
	domain.DeployActive:    {"live", "success"},
	domain.DeploySleeping:  {"asleep", "info"},
	domain.DeployPaused:    {"paused", "info"},
	domain.DeployRemoved:   {"replaced", "info"},
	domain.DeployFailed:    {"failed", "critical"},
	domain.DeployCrashed:   {"crashed", "critical"},
	domain.DeployCancelled: {"cancelled", "info"},
}

// deploymentMessage shows a deployment's state with the buttons that fit it.
func (s *Service) deploymentMessage(ctx context.Context, t *target, d *domain.Deployment) *chatv1.Message {
	w, ok := stateWords[d.State]
	if !ok {
		w.word, w.severity = string(d.State), "info"
	}
	if t.machine && d.State == domain.DeployPaused {
		w.word = "off"
	}
	switch l := domain.ListenWord(d.State, d.Message); l { // it runs, and nothing listens on its port
	case "":
	case "starting":
		w.word, w.severity = l, "info"
	default:
		w.word, w.severity = l, "warning"
	}
	m := &chatv1.Message{Title: fmt.Sprintf("%s › %s: %s", t.resName, t.env.Name, w.word), Severity: w.severity, Text: d.Message,
		Link: s.link("/p/" + t.project.ID + "/e/" + t.env.ID), LinkLabel: "Open in Kild", Footer: d.ID}
	m.Fields = append(m.Fields, &chatv1.Field{Name: "Project", Value: t.project.Name}, &chatv1.Field{Name: "Revision", Value: "#" + strconv.FormatInt(d.Revision, 10)})
	if d.TriggeredBy != "" {
		if u, err := s.Store.GetUser(ctx, d.TriggeredBy); err == nil {
			m.Fields = append(m.Fields, &chatv1.Field{Name: "Started by", Value: u.Name})
		}
	}
	if d.RollbackOf != "" {
		m.Fields = append(m.Fields, &chatv1.Field{Name: "Rollback of", Value: d.RollbackOf})
	}
	switch d.State {
	case domain.DeployWaiting:
		if crq := s.openApproval(ctx, t.env.ID, d.ID); crq != "" {
			m.Text = strings.TrimSpace(m.Text + "\nWaiting for approval (" + crq + ").")
			m.Buttons = append(m.Buttons, &chatv1.Button{ActionId: "approve:" + crq, Label: "Approve", Style: "primary"},
				&chatv1.Button{ActionId: "reject:" + crq, Label: "Reject", Style: "danger"})
		}
	case domain.DeployActive:
		if prev := s.previous(ctx, d); prev != "" {
			m.Buttons = append(m.Buttons, &chatv1.Button{ActionId: "rollback:" + prev, Label: "Roll back", Style: "danger"})
		}
	}
	if d.State != domain.DeployQueued && d.State != domain.DeployWaiting {
		m.Buttons = append(m.Buttons, &chatv1.Button{ActionId: "logs:" + d.ResourceID, Label: "View logs"})
	}
	return m
}

// openApproval is the open deploy approval that holds a deployment, or "".
func (s *Service) openApproval(ctx context.Context, envID, depID string) string {
	rs, err := envs.ListRequests(ctx, s.Store, envID, envs.RequestOpen)
	if err != nil {
		return ""
	}
	for _, r := range rs {
		if r.Kind == envs.KindDeploy && slices.Contains(r.DeploymentIDs, depID) {
			return r.ID
		}
	}
	return ""
}

// hasRun: a deployment in state s went live once. A replaced one may stay
// draining for days, for the workflow runs that began in it (D434).
func hasRun(s domain.DeploymentState) bool {
	return s == domain.DeployRemoved || s == domain.DeployDraining || s == domain.DeploySleeping || s == domain.DeployActive
}

// previous is the newest earlier deployment of the same resource that ran (the Roll back target).
func (s *Service) previous(ctx context.Context, d *domain.Deployment) string {
	l, err := s.Store.ListDeployments(ctx, store.DeploymentFilter{ResourceID: d.ResourceID}, store.Page{Limit: 20})
	if err != nil {
		return ""
	}
	seen := false
	for _, x := range l.Items {
		if x.ID == d.ID {
			seen = true
			continue
		}
		if seen && hasRun(x.State) {
			return x.ID
		}
	}
	return ""
}
