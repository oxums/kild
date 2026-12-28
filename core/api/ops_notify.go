package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/vars"
)

// notifyRedactor masks a project's secrets in notifications: the secret
// variable values of every environment (one HeadDocuments query) and the
// token patterns logs sharing uses.
func (s *Server) notifyRedactor(ctx context.Context, projectID string) (func(string) string, error) {
	r := s.newRedactor(nil)
	if projectID != "" {
		envs, err := s.st.ListEnvironments(ctx, projectID)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(envs))
		for _, e := range envs {
			ids = append(ids, e.ID)
		}
		heads, err := s.st.HeadDocuments(ctx, ids)
		if err != nil {
			return nil, err
		}
		for envID, rev := range heads {
			r.values = append(r.values, s.newRedactor(vars.OpenDocument(ctx, vars.NewOpener(s.st.Sealer(), s.st, envID), rev.Document)).values...)
		}
		slices.Sort(r.values)
		r.values = slices.Compact(r.values)
		sort.SliceStable(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
	}
	return func(t string) string { out, _ := r.redact(t); return out }, nil
}

var notifySendLimit shareLimiter

type unreadOut struct {
	Body struct {
		Unread int `json:"unread" doc:"Unread entries, counted up to notify.inbox.unread_cap."`
	}
}

func unreadBody(n int) *unreadOut { o := &unreadOut{}; o.Body.Unread = n; return o }

// registerNotify: notification channels, preferences, the in-app inbox and custom sends (core/notify).
func (s *Server) registerNotify() {
	n := s.p2.notify
	tags := []string{"Notifications"}

	// self checks the caller may act on their own notifications (project and deploy tokens may not).
	self := func(ctx context.Context, act authz.Action) (*auth.Principal, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, err
		}
		return p, s.Authz.Check(ctx, p, act, authz.Resource{Kind: authz.KindUser, ID: p.User.ID})
	}

	// ---- inbox ----

	type inboxIn struct {
		PageQuery
		Unread bool `query:"unread" doc:"Only unread entries."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-notifications", Method: http.MethodGet, Path: "/v1/me/notifications", Tags: tags,
		Summary: "Your in-app inbox", Description: "Newest first, with the unread count. Live: `notification.created` and `notification.changed` on the `user` topic."},
		func(ctx context.Context, in *inboxIn) (*struct{ Body *notify.InboxPage }, error) {
			p, err := self(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			page, err := n.Inbox(ctx, p.User.ID, in.Unread, in.page())
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *notify.InboxPage }{page}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "count-unread-notifications", Method: http.MethodGet, Path: "/v1/me/notifications/unread-count", Tags: tags,
		Summary: "How many inbox entries are unread"},
		func(ctx context.Context, _ *empty) (*unreadOut, error) {
			p, err := self(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			c, err := n.Unread(ctx, p.User.ID)
			return unreadBody(c), s.fail(err)
		})

	type readIn struct {
		Body struct {
			IDs  []string `json:"ids" minItems:"1" maxItems:"500"`
			Read *bool    `json:"read,omitempty" doc:"Default true; false marks them unread."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "mark-notifications-read", Method: http.MethodPost, Path: "/v1/me/notifications/read", Tags: tags,
		Summary: "Mark inbox entries read or unread", Description: "Unknown ids are skipped. Answers the new unread count."},
		func(ctx context.Context, in *readIn) (*unreadOut, error) {
			p, err := self(ctx, authz.Edit)
			if err != nil {
				return nil, s.fail(err)
			}
			c, err := n.MarkRead(ctx, p.User.ID, in.Body.IDs, in.Body.Read == nil || *in.Body.Read)
			return unreadBody(c), s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "mark-all-notifications-read", Method: http.MethodPost, Path: "/v1/me/notifications/read-all", Tags: tags,
		Summary: "Mark every inbox entry read"},
		func(ctx context.Context, _ *empty) (*unreadOut, error) {
			p, err := self(ctx, authz.Edit)
			if err != nil {
				return nil, s.fail(err)
			}
			c, err := n.MarkAllRead(ctx, p.User.ID)
			return unreadBody(c), s.fail(err)
		})

	type idsIn struct {
		Body struct {
			IDs []string `json:"ids" minItems:"1" maxItems:"500"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-notifications", Method: http.MethodPost, Path: "/v1/me/notifications/delete", Tags: tags,
		Summary: "Delete several inbox entries", Description: "Unknown ids are skipped. Answers the new unread count."},
		func(ctx context.Context, in *idsIn) (*unreadOut, error) {
			p, err := self(ctx, authz.Edit)
			if err != nil {
				return nil, s.fail(err)
			}
			c, err := n.DeleteInboxMany(ctx, p.User.ID, in.Body.IDs)
			return unreadBody(c), s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "clear-read-notifications", Method: http.MethodPost, Path: "/v1/me/notifications/clear-read", Tags: tags,
		Summary: "Delete every read inbox entry"},
		func(ctx context.Context, _ *empty) (*struct {
			Body struct {
				Deleted int `json:"deleted"`
			}
		}, error) {
			p, err := self(ctx, authz.Edit)
			if err != nil {
				return nil, s.fail(err)
			}
			c, err := n.ClearRead(ctx, p.User.ID)
			out := &struct {
				Body struct {
					Deleted int `json:"deleted"`
				}
			}{}
			out.Body.Deleted = c
			return out, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "delete-notification", Method: http.MethodDelete, Path: "/v1/me/notifications/{id}", Tags: tags,
		Summary: "Delete an inbox entry", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := self(ctx, authz.Edit)
			if err != nil {
				return nil, s.fail(err)
			}
			_, err = n.DeleteInbox(ctx, p.User.ID, in.ID)
			return nil, s.fail(err)
		})

	// ---- preferences ----

	huma.Register(s.api, huma.Operation{OperationID: "get-notification-preferences", Method: http.MethodGet, Path: "/v1/me/notification-preferences", Tags: tags,
		Summary: "Your muted events and quiet hours"},
		func(ctx context.Context, _ *empty) (*struct{ Body notify.NotificationPrefs }, error) {
			p, err := self(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			prefs, err := n.Prefs(ctx, p.User.ID)
			return &struct{ Body notify.NotificationPrefs }{prefs}, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "set-notification-preferences", Method: http.MethodPut, Path: "/v1/me/notification-preferences", Tags: tags,
		Summary: "Set your muted events and quiet hours",
		Description: "Muted event patterns are never delivered to you (personal channels and the inbox). Quiet hours hold back your personal email, " +
			"Slack, Discord and webhook deliveries until they end; critical notifications and the inbox are never held."},
		func(ctx context.Context, in *struct{ Body notify.NotificationPrefs }) (*struct{ Body notify.NotificationPrefs }, error) {
			p, err := self(ctx, authz.Edit)
			if err != nil {
				return nil, s.fail(err)
			}
			prefs, err := n.SetPrefs(ctx, p.User.ID, in.Body)
			return &struct{ Body notify.NotificationPrefs }{prefs}, s.fail(err)
		})

	// ---- catalog ----

	huma.Register(s.api, huma.Operation{OperationID: "list-notification-events", Method: http.MethodGet, Path: "/v1/notifications/events", Tags: tags,
		Summary: "Events you can subscribe channels to", Description: "Sorted by group then name. Channel patterns match these names: *, a group prefix like alert.*, or one name."},
		func(ctx context.Context, _ *empty) (*struct{ Body []notify.EventType }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []notify.EventType }{notify.Events()}, nil
		})

	// ---- channels: personal (/v1/me/…) and project (/v1/projects/{id}/…), same shapes ----

	// scopeOf checks act on the scope and returns its id. Personal channels
	// need Edit on yourself to change; project channels Read to list, Manage to change.
	scopeOf := func(ctx context.Context, kind, projectID string, act authz.Action) (string, *auth.Principal, error) {
		if kind == notify.ScopeUser {
			if act == authz.Manage {
				act = authz.Edit
			}
			p, err := self(ctx, act)
			if err != nil {
				return "", nil, err
			}
			return p.User.ID, p, nil
		}
		p, err := me(ctx)
		if err != nil {
			return "", nil, err
		}
		if _, err := s.Authz.Project(ctx, p, act, projectID); err != nil {
			return "", nil, err
		}
		return projectID, p, nil
	}
	owned := func(ctx context.Context, kind, projectID, chID string) (*notify.NotificationChannel, *auth.Principal, error) {
		scopeID, p, err := scopeOf(ctx, kind, projectID, authz.Manage)
		if err != nil {
			return nil, nil, err
		}
		c, err := n.Channel(ctx, chID)
		if err != nil {
			return nil, nil, err
		}
		if c.Scope != kind || c.ScopeID != scopeID {
			return nil, nil, problem(http.StatusNotFound, "not_found", "Not found", "No notification channel "+chID+" here.")
		}
		return c, p, nil
	}
	type chList = struct{ Body []*notify.NotificationChannel }
	type chOne = struct{ Body *notify.NotificationChannel }
	type chNew = struct {
		Body *notify.NotificationChannelCreated
	}
	type chTest = struct{ Body notify.ChannelTestResult }
	// note writes down who changed where notifications go.
	note := func(ctx context.Context, action string, c *notify.NotificationChannel) {
		e := audit.Entry{Action: "notify.channel_" + action, TargetKind: "notification_channel", TargetID: c.ID, TargetName: c.Name, Meta: map[string]any{"type": c.Type, "scope": c.Scope}}
		if c.Scope == notify.ScopeProject {
			e.ProjectID = c.ScopeID
		}
		s.auditQuiet(ctx, e)
	}
	list := func(ctx context.Context, kind, projectID string) (*chList, error) {
		scopeID, _, err := scopeOf(ctx, kind, projectID, authz.Read)
		if err != nil {
			return nil, s.fail(err)
		}
		l, err := n.Channels(ctx, kind, scopeID)
		return &chList{l}, s.fail(err)
	}
	create := func(ctx context.Context, kind, projectID string, in notify.NotificationChannelInput) (*chNew, error) {
		scopeID, _, err := scopeOf(ctx, kind, projectID, authz.Manage)
		if err != nil {
			return nil, s.fail(err)
		}
		if err := s.checkChannelEnvs(ctx, kind, scopeID, in.EnvironmentIDs); err != nil {
			return nil, s.fail(err)
		}
		c, err := n.CreateChannel(ctx, kind, scopeID, in)
		if err != nil {
			return nil, s.fail(err)
		}
		note(ctx, "created", &c.NotificationChannel)
		return &chNew{c}, nil
	}
	update := func(ctx context.Context, kind, projectID, chID string, in notify.NotificationChannelInput) (*chOne, error) {
		c, _, err := owned(ctx, kind, projectID, chID)
		if err != nil {
			return nil, s.fail(err)
		}
		if err := s.checkChannelEnvs(ctx, c.Scope, c.ScopeID, in.EnvironmentIDs); err != nil {
			return nil, s.fail(err)
		}
		out, err := n.UpdateChannel(ctx, c.ID, in)
		if err != nil {
			return nil, s.fail(err)
		}
		note(ctx, "updated", out)
		return &chOne{out}, nil
	}
	remove := func(ctx context.Context, kind, projectID, chID, confirm string) (*empty, error) {
		c, _, err := owned(ctx, kind, projectID, chID)
		if err != nil {
			return nil, s.fail(err)
		}
		if c.Scope == notify.ScopeProject && confirm != c.Name {
			return nil, confirmRequired("Deleting the channel "+c.Name+" stops the team's notifications to it and", "?confirm="+url.QueryEscape(c.Name))
		}
		if err := n.DeleteChannel(ctx, c.ID); err != nil {
			return nil, s.fail(err)
		}
		note(ctx, "deleted", c)
		return nil, nil
	}
	test := func(ctx context.Context, kind, projectID, chID string) (*chTest, error) {
		c, p, err := owned(ctx, kind, projectID, chID)
		if err != nil {
			return nil, s.fail(err)
		}
		return &chTest{n.TestChannel(ctx, c, p.User)}, nil
	}
	const (
		createDoc = "Types: email (SMTP, notify.smtp.*; personal channels without addresses mail you), slack and discord (incoming-webhook URL), " +
			"webhook (Standard Webhooks signed JSON; the whsec_ secret is in this answer only), inapp (the dashboard inbox). " +
			"Events default to [\"*\"], minSeverity to warning."
		testDoc = "Sends now (not queued) and answers what happened: ok, the receiver's HTTP status, and on failure why and how to fix it. " +
			"The outcome is recorded as the channel's last success or error."
		projectNote = " Needs Manage on the project (project owner or workspace admin)."
	)

	// personal
	const myPath = "/v1/me/notification-channels"
	huma.Register(s.api, huma.Operation{OperationID: "list-my-notification-channels", Method: http.MethodGet, Path: myPath, Tags: tags,
		Summary: "Your personal notification channels", Description: "URLs are masked; signing secrets are never shown again."},
		func(ctx context.Context, _ *empty) (*chList, error) { return list(ctx, notify.ScopeUser, "") })
	huma.Register(s.api, huma.Operation{OperationID: "create-my-notification-channel", Method: http.MethodPost, Path: myPath, Tags: tags,
		Summary: "Add a personal notification channel", Description: createDoc + " Personal channels may filter by projectIds.", DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *struct {
			Body notify.NotificationChannelInput
		}) (*chNew, error) {
			return create(ctx, notify.ScopeUser, "", in.Body)
		})
	huma.Register(s.api, huma.Operation{OperationID: "update-my-notification-channel", Method: http.MethodPatch, Path: myPath + "/{id}", Tags: tags,
		Summary: "Change a personal notification channel", Description: "Only the fields sent change; an empty url keeps the stored one."},
		func(ctx context.Context, in *struct {
			ID   string `path:"id"`
			Body notify.NotificationChannelInput
		}) (*chOne, error) {
			return update(ctx, notify.ScopeUser, "", in.ID, in.Body)
		})
	huma.Register(s.api, huma.Operation{OperationID: "delete-my-notification-channel", Method: http.MethodDelete, Path: myPath + "/{id}", Tags: tags,
		Summary: "Delete a personal notification channel", Description: "Queued deliveries to it are dropped.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *idPath) (*empty, error) {
			return remove(ctx, notify.ScopeUser, "", in.ID, "")
		})
	huma.Register(s.api, huma.Operation{OperationID: "test-my-notification-channel", Method: http.MethodPost, Path: myPath + "/{id}/test", Tags: tags,
		Summary: "Send a test notification to a personal channel", Description: testDoc},
		func(ctx context.Context, in *idPath) (*chTest, error) { return test(ctx, notify.ScopeUser, "", in.ID) })

	// project
	const projPath = "/v1/projects/{id}/notification-channels"
	type projCh struct {
		ID        string `path:"id" doc:"Project id."`
		ChannelID string `path:"channelId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-project-notification-channels", Method: http.MethodGet, Path: projPath, Tags: tags,
		Summary: "A project's notification channels (team rules)", Description: "Anyone who may read the project sees them; URLs are masked."},
		func(ctx context.Context, in *idPath) (*chList, error) { return list(ctx, notify.ScopeProject, in.ID) })
	huma.Register(s.api, huma.Operation{OperationID: "create-project-notification-channel", Method: http.MethodPost, Path: projPath, Tags: tags,
		Summary: "Add a notification channel to a project", Description: createDoc + projectNote, DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *struct {
			ID   string `path:"id"`
			Body notify.NotificationChannelInput
		}) (*chNew, error) {
			return create(ctx, notify.ScopeProject, in.ID, in.Body)
		})
	huma.Register(s.api, huma.Operation{OperationID: "update-project-notification-channel", Method: http.MethodPatch, Path: projPath + "/{channelId}", Tags: tags,
		Summary: "Change a project notification channel", Description: "Only the fields sent change; an empty url keeps the stored one." + projectNote},
		func(ctx context.Context, in *struct { // explicit fields: Huma leaves path params of an embedded local struct empty
			ID        string `path:"id" doc:"Project id."`
			ChannelID string `path:"channelId"`
			Body      notify.NotificationChannelInput
		}) (*chOne, error) {
			return update(ctx, notify.ScopeProject, in.ID, in.ChannelID, in.Body)
		})
	huma.Register(s.api, huma.Operation{OperationID: "delete-project-notification-channel", Method: http.MethodDelete, Path: projPath + "/{channelId}", Tags: tags,
		Summary: "Delete a project notification channel", DefaultStatus: http.StatusNoContent,
		Description: "Needs confirm=<channel name> (428 confirmation_required without it). Queued deliveries to it are dropped." + projectNote},
		func(ctx context.Context, in *struct {
			ID        string `path:"id" doc:"Project id."`
			ChannelID string `path:"channelId"`
			Confirm   string `query:"confirm" doc:"The channel's name, to confirm."`
		}) (*empty, error) {
			return remove(ctx, notify.ScopeProject, in.ID, in.ChannelID, in.Confirm)
		})
	huma.Register(s.api, huma.Operation{OperationID: "test-project-notification-channel", Method: http.MethodPost, Path: projPath + "/{channelId}/test", Tags: tags,
		Summary: "Send a test notification to a project channel", Description: testDoc + projectNote},
		func(ctx context.Context, in *projCh) (*chTest, error) {
			return test(ctx, notify.ScopeProject, in.ID, in.ChannelID)
		})

	// ---- custom notifications from apps and scripts ----

	type sendIn struct {
		ID   string `path:"id"`
		Body struct {
			Event         string            `json:"event,omitempty" doc:"A registered event (GET /v1/notifications/events). Default custom.message."`
			Severity      notify.Severity   `json:"severity,omitempty" enum:"info,warning,critical" doc:"Default: the event's usual severity."`
			Title         string            `json:"title" minLength:"1" maxLength:"200"`
			Body          string            `json:"body,omitempty" maxLength:"4000"`
			Link          string            `json:"link,omitempty" maxLength:"2000" doc:"A dashboard path (/p/…) or an http(s) address."`
			EnvironmentID string            `json:"environmentId,omitempty" doc:"Scope it to one environment (environment channel filters apply). Project tokens bound to an environment must name it."`
			ResourceID    string            `json:"resourceId,omitempty"`
			Fields        map[string]string `json:"fields,omitempty" maxProperties:"25" doc:"Key facts, shown as a small table."`
			DedupKey      string            `json:"dedupKey,omitempty" maxLength:"200" doc:"Sent once per notify.dedup_window for the same key."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "send-project-notification", Method: http.MethodPost, Path: "/v1/projects/{id}/notifications", Tags: tags,
		Summary: "Send a notification to a project's channels and people", DefaultStatus: http.StatusAccepted,
		Description: "Routed like Kild's own notifications: the project's channels, the personal channels of everyone who may read the project, " +
			"and their inboxes. Needs Edit on the project (or on environmentId). Secrets of the project are masked. Rate limited per caller (notify.api.rate.*): 429 with Retry-After."},
		func(ctx context.Context, in *sendIn) (*struct {
			Body struct {
				Deduped bool `json:"deduped" doc:"True when an identical dedupKey was sent within notify.dedup_window: nothing was sent."`
			}
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.EnvironmentID != "" {
				e, _, err := s.Authz.Env(ctx, p, authz.Edit, in.Body.EnvironmentID)
				if err != nil {
					return nil, s.fail(err)
				}
				if e.ProjectID != in.ID {
					return nil, problem(http.StatusUnprocessableEntity, "invalid", "Environment of another project", "environmentId "+e.ID+" is not in project "+in.ID+".")
				}
			} else if _, err := s.Authz.Project(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			rateMax, rateWin := notify.SendLimit(s.cfg)
			if wait := notifySendLimit.take(p.User.ID, rateMax, rateWin, time.Now()); wait > 0 {
				pr := problem(http.StatusTooManyRequests, "rate_limited", "Too many notifications",
					fmt.Sprintf("You sent %d notifications in %s, the most allowed (notify.api.rate.max / notify.api.rate.window). Try again in %s, or use dedupKey to collapse repeats.",
						rateMax, rateWin, wait.Round(time.Second)))
				pr.RetryAfter = int(wait.Seconds()) + 1
				return nil, huma.ErrorWithHeaders(pr, http.Header{"Retry-After": {fmt.Sprint(pr.RetryAfter)}})
			}
			b := in.Body
			if b.Event == "" {
				b.Event = "custom.message"
			}
			deduped, err := n.SendResult(ctx, notify.Notification{Event: b.Event, Severity: b.Severity, Title: b.Title, Body: b.Body, Link: b.Link,
				ProjectID: in.ID, EnvironmentID: b.EnvironmentID, ResourceID: b.ResourceID, Fields: b.Fields, DedupKey: b.DedupKey})
			if err != nil {
				return nil, s.fail(err)
			}
			out := &struct {
				Body struct {
					Deduped bool `json:"deduped" doc:"True when an identical dedupKey was sent within notify.dedup_window: nothing was sent."`
				}
			}{}
			out.Body.Deduped = deduped
			return out, nil
		})

	// ---- SMTP check for admins ----

	type smtpIn struct {
		Body struct {
			To string `json:"to,omitempty" format:"email" doc:"Default: your own address."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "test-smtp", Method: http.MethodPost, Path: "/v1/admin/notifications/smtp-test", Tags: tags,
		Summary: "Send a test email with the SMTP settings (admins)",
		Description: "Uses notify.smtp.* as saved now and answers what happened; failures say why and which setting to fix " +
			"(sign-in refused → notify.smtp.username/password; connection refused → host/port; TLS mismatch → notify.smtp.tls)."},
		func(ctx context.Context, in *smtpIn) (*struct{ Body notify.ChannelTestResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
				return nil, s.fail(err)
			}
			to := strings.TrimSpace(in.Body.To)
			if to == "" {
				to = p.User.Email
			}
			return &struct{ Body notify.ChannelTestResult }{n.SMTPTest(ctx, to)}, nil
		})
}

// checkChannelEnvs: a channel's environment filter may only name environments of its project.
func (s *Server) checkChannelEnvs(ctx context.Context, scope, scopeID string, envIDs *[]string) error {
	if envIDs == nil || len(*envIDs) == 0 || scope != notify.ScopeProject {
		return nil
	}
	envs, err := s.st.ListEnvironments(ctx, scopeID)
	if err != nil {
		return err
	}
	for _, id := range *envIDs {
		if !slices.ContainsFunc(envs, func(e *domain.Environment) bool { return e.ID == id }) {
			return problem(http.StatusUnprocessableEntity, "invalid", "Unknown environment", "environmentIds: "+id+" is not an environment of this project.")
		}
	}
	return nil
}
