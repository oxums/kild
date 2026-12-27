package chatops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/store"
	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
	"github.com/lu2000luk/kild/gen/kild/chat/v1/chatv1connect"
)

// Suggestions while someone fills in a command (D398). The platform waits
// for them and forgets the request, so nothing is deduplicated or
// remembered, and whatever goes wrong shows none: typing a name still works.

const (
	// shortcut: later projects' environments are not looked at; search names in the store when someone sees more than this many.
	suggestEnvironments = 200
	suggestMost         = 100 // sent to the component, which keeps what its platform shows (Discord: 25)
)

// suggest answers with suggestions, or with empty when there are none in time.
func (s *Service) suggest(ctx context.Context, cl chatv1connect.ChatServiceClient, instance string, in *chatv1.Interaction, empty Answer, deadline time.Time) Answer {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	done := make(chan Answer, 1)
	s.wg.Add(1)
	go func() { // so a store that does not stop in time cannot hold the answer
		defer s.wg.Done()
		a, err := s.choices(ctx, cl, instance, in)
		if err != nil {
			if ctx.Err() == nil {
				s.Log.Warn("chat suggestions failed", "instance", instance, "field", in.Focus, "err", err)
			}
			a = empty
		}
		done <- a
	}()
	select {
	case a := <-done:
		return a
	case <-ctx.Done():
		s.Log.Debug("chat suggestions took too long (chat.suggest.wait)", "instance", instance, "field", in.Focus)
		return empty
	}
}

func (s *Service) choices(ctx context.Context, cl chatv1connect.ChatServiceClient, instance string, in *chatv1.Interaction) (Answer, error) {
	c := &call{s: s, instance: instance, prefix: s.prefix(ctx, instance, in), in: in}
	list, err := c.suggestions(ctx)
	if err != nil {
		return Answer{}, err
	}
	res, err := cl.Choices(ctx, connect.NewRequest(&chatv1.ChoicesRequest{Choices: list[:min(len(list), suggestMost)]}))
	if err != nil {
		return Answer{}, err
	}
	return Answer{Status: 200, ContentType: res.Msg.ContentType, Body: res.Msg.Body}, nil
}

// suggestions are the values for the field being typed, as the linked user.
func (c *call) suggestions(ctx context.Context) ([]*chatv1.Choice, error) {
	_, u, err := c.s.Linked(ctx, c.instance, c.in.UserId)
	switch {
	case errors.Is(err, ErrUnlinked):
		return []*chatv1.Choice{{Name: "Link your Kild account first: run " + c.prefix + "link", Value: "link"}}, nil
	case err != nil:
		return nil, err
	case u.DisabledAt != nil:
		return []*chatv1.Choice{{Name: "Your Kild account is disabled: ask an admin to enable it", Value: "disabled"}}, nil
	}
	c.user = u
	all, byID, err := c.visible(ctx)
	if err != nil {
		return nil, err
	}
	f, typed := c.in.Fields, c.in.Fields[c.in.Focus]
	switch c.in.Focus {
	case "service":
		es := within(all, byID, splitEnvironment(f["environment"]))
		return c.suggestServices(ctx, es, byID, typed)
	case "environment":
		es := all
		if f["service"] != "" {
			in, name := splitService(f["service"])
			ts, err := c.find(ctx, within(all, byID, in), byID, name)
			if err != nil {
				return nil, err
			}
			es = slices.DeleteFunc(slices.Clone(all), func(e *domain.Environment) bool {
				return !slices.ContainsFunc(ts, func(t *target) bool { return t.env == e })
			})
		}
		var out []*chatv1.Choice
		for _, e := range es {
			out = append(out, &chatv1.Choice{Name: e.Name + " · " + byID[e.ProjectID].Name, Value: e.ProjectID + "/" + e.ID})
		}
		return matching(out, typed), nil
	case "request":
		return c.suggestRequests(ctx, all, byID, typed)
	}
	return nil, nil
}

// visible are the environments of the projects the user can see, those of
// the channel's projects first.
func (c *call) visible(ctx context.Context) ([]*domain.Environment, map[string]*domain.Project, error) {
	l, err := c.s.Store.ListProjects(ctx, store.ProjectFilter{UserID: c.user.ID}, store.Page{Limit: 1000})
	if err != nil {
		return nil, nil, err
	}
	here := c.channelProjects(ctx)
	rank := func(projectID string) int {
		if slices.Contains(here, projectID) {
			return 0
		}
		return 1
	}
	all, _, byID, err := c.environments(ctx, l.Items)
	if err != nil {
		return nil, nil, err
	}
	slices.SortStableFunc(all, func(a, b *domain.Environment) int { return cmp.Compare(rank(a.ProjectID), rank(b.ProjectID)) })
	return all[:min(len(all), suggestEnvironments)], byID, nil
}

func (c *call) suggestServices(ctx context.Context, es []*domain.Environment, byID map[string]*domain.Project, typed string) ([]*chatv1.Choice, error) {
	heads, err := c.s.heads(ctx, es)
	if err != nil {
		return nil, err
	}
	var out []*chatv1.Choice
	for _, e := range es {
		rev := heads[e.ID]
		if rev == nil || rev.Document == nil {
			continue
		}
		var here []*chatv1.Choice
		for id, r := range rev.Document.Resources {
			if c.in.Text != "status" && slices.Contains([]domain.ResourceKind{domain.KindBucket, domain.KindVolume, domain.KindQueue, domain.KindKV}, r.Kind) {
				continue // nothing to deploy, roll back or read logs of
			}
			t := target{project: byID[e.ProjectID], env: e, resID: id}
			here = append(here, &chatv1.Choice{Name: r.Name + " · " + t.project.Name + " / " + e.Name, Value: t.path()})
		}
		slices.SortFunc(here, func(a, b *chatv1.Choice) int {
			return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Value, b.Value))
		})
		out = append(out, here...)
	}
	return matching(out, typed), nil
}

// suggestRequests are the open change requests of environments the user can
// see: reading them needs no more than seeing the project (core/authz), and
// deciding checks the user's right again.
func (c *call) suggestRequests(ctx context.Context, es []*domain.Environment, byID map[string]*domain.Project, typed string) ([]*chatv1.Choice, error) {
	envOf := map[string]*domain.Environment{}
	ids := make([]string, len(es))
	for i, e := range es {
		ids[i], envOf[e.ID] = e.ID, e
	}
	rs, err := envs.OpenRequests(ctx, c.s.Store, ids)
	if err != nil {
		return nil, err
	}
	rs = slices.DeleteFunc(rs, func(r *envs.ChangeRequest) bool { return r.ExpiresAt != nil && !c.s.Now().Before(*r.ExpiresAt) })
	var used []*domain.Environment
	for _, r := range rs {
		if e := envOf[r.EnvironmentID]; !slices.Contains(used, e) {
			used = append(used, e)
		}
	}
	heads, err := c.s.heads(ctx, used)
	if err != nil {
		return nil, err
	}
	var out []*chatv1.Choice
	for _, r := range rs {
		e := envOf[r.EnvironmentID]
		what := fmt.Sprintf("%d changes", r.Changes)
		if r.Changes == 1 {
			what = "1 change"
		}
		if r.Kind == envs.KindDeploy {
			var names []string
			if rev := heads[e.ID]; rev != nil && rev.Document != nil {
				for _, id := range r.ResourceIDs {
					if x := rev.Document.Resources[id]; x != nil {
						names = append(names, x.Name)
					}
				}
			}
			what = strings.TrimSpace("Deploy " + strings.Join(names, ", "))
		}
		name := what + " · " + byID[e.ProjectID].Name + " / " + e.Name
		if m := strings.Join(strings.Fields(r.Message), " "); m != "" {
			name += " · " + m // last: it is what gets cut
		}
		out = append(out, &chatv1.Choice{Name: name, Value: r.ID})
	}
	return matching(out, typed), nil
}

// matching keeps the choices whose name has every typed word, those starting
// with what was typed first, and tells ones that are called the same apart.
func matching(list []*chatv1.Choice, typed string) []*chatv1.Choice {
	typed = strings.ToLower(strings.TrimSpace(typed))
	words := strings.FieldsFunc(typed, func(r rune) bool { return r == ' ' || r == '/' || r == '·' })
	names := map[string]int{}
	var out []*chatv1.Choice
	for _, ch := range list {
		name := strings.ToLower(ch.Name)
		if ch.Value != typed && slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(name, w) }) {
			continue
		}
		names[ch.Name]++
		out = append(out, ch)
	}
	first := func(ch *chatv1.Choice) int {
		if strings.HasPrefix(strings.ToLower(ch.Name), typed) {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(out, func(a, b *chatv1.Choice) int { return cmp.Compare(first(a), first(b)) })
	for _, ch := range out {
		if names[ch.Name] > 1 {
			ch.Name += " (" + ch.Value[max(len(ch.Value)-6, 0):] + ")"
		}
	}
	return out
}
