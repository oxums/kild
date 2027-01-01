package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/chatops"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
	"github.com/lu2000luk/kild/gen/kild/chat/v1/chatv1connect"
)

// Chat operations (chat/*, core/chatops, D209, D259 to D262): the public
// interactions URL each platform calls, the chat instances with their setup
// values, linked identities, the link confirmation, and a project's chat
// subscriptions (its notification channels of type chat). Bot tokens and
// signing secrets live in the component's sealed config: nothing here
// returns them.

// chatComps reaches chat/* instances through the component host.
type chatComps struct{ s *Server }

func (c chatComps) Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) {
	return c.s.deploy.Components().Instances(ctx, kind)
}

func (c chatComps) Chat(id string) (chatv1connect.ChatServiceClient, error) {
	conn, err := c.s.host.Conn(id)
	if err != nil {
		return nil, err
	}
	return chatv1connect.NewChatServiceClient(conn.HTTPClient, conn.BaseURL), nil
}

// chatAPI runs an operation as a linked user through the server's own mux.
type chatAPI struct{ s *Server }

func (a chatAPI) Call(ctx context.Context, u *domain.User, method, path string, body any) (int, []byte) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return http.StatusInternalServerError, nil
		}
		rd = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, path, rd)
	if err != nil {
		return http.StatusBadRequest, nil
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("User-Agent", "Kild chat")
	p := &auth.Principal{User: u}
	r = r.WithContext(context.WithValue(r.Context(), reqKey{}, r))
	r = r.WithContext(a.s.auditClient(r, p))
	r = r.WithContext(store.WithActor(context.WithValue(r.Context(), principalKey{}, p), u.ID))
	rec := &opRecorder{h: http.Header{}}
	a.s.mux.ServeHTTP(rec, r)
	if rec.code == 0 {
		rec.code = http.StatusOK
	}
	return rec.code, rec.buf.Bytes()
}

func (s *Server) initChat() {
	if s.host == nil {
		return
	}
	var n notify.Sender
	var subs chatops.Subs
	if s.p2.notify != nil {
		n, subs = s.p2.notify, s.p2.notify
	}
	s.chatops = chatops.New(&chatops.Service{Store: s.st, Config: s.cfg, Components: chatComps{s}, API: chatAPI{s}, Notify: n, Subs: subs,
		Redact: s.notifyRedactor, PublicURL: s.publicURL, Log: s.log})
	if s.p2.notify != nil {
		s.p2.notify.SetChat(s.chatops.Deliver)
	}
}

func (s *Server) startChat(ctx context.Context) {
	if s.chatops != nil {
		s.chatops.Start(ctx)
	}
}

// stopChat waits for a message that is on its way, for as long as the shutdown may take.
func (s *Server) stopChat(ctx context.Context) {
	if s.chatops == nil {
		return
	}
	done := make(chan struct{})
	go func() { s.chatops.Settle(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *Server) chatOn() error {
	if s.chatops == nil {
		return problem(http.StatusServiceUnavailable, "unavailable", "Chat needs components",
			"This server runs without a component host, so it cannot reach a Discord or Slack component. Start kild serve with components enabled.")
	}
	if !chatops.Flag.On(s.cfg, config.Instance) {
		return problem(http.StatusNotFound, "feature_off", "Chat operations are turned off",
			"An admin turned flags.chat off. Turn it on: kild config set flags.chat true.")
	}
	return nil
}

// isChatIngest: the public interactions path, which applies chat.ingest.max_bytes itself.
func isChatIngest(p string) bool {
	return strings.HasPrefix(p, "/v1/chat/") && strings.HasSuffix(p, "/interactions")
}

// serveChatIngest hands the untouched request to the instance's component.
func (s *Server) serveChatIngest(w http.ResponseWriter, r *http.Request) {
	if s.chatops == nil {
		writeProblem(w, http.StatusServiceUnavailable, "unavailable", "Chat needs components", "This server runs without a component host.")
		return
	}
	limit := int64(chatops.SetMaxBody.Get(s.cfg, config.Instance))
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Interaction too large", fmt.Sprintf("Chat interactions are limited to %d bytes (chat.ingest.max_bytes).", limit))
		return
	}
	headers := map[string]string{}
	for k, v := range r.Header {
		headers[strings.ToLower(k)] = strings.Join(v, ",")
	}
	a := s.chatops.Ingest(r.Context(), r.PathValue("instance"), r.Method, headers, body)
	if a.ContentType != "" {
		w.Header().Set("Content-Type", a.ContentType)
	}
	w.WriteHeader(a.Status)
	_, _ = w.Write(a.Body) // the platform hung up: nothing to do
}

// ChatInstance is a chat/* instance with what its setup needs.
type ChatInstance struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Component           string `json:"component" doc:"chat/discord, chat/slack or chat/fake."`
	Platform            string `json:"platform"`
	InteractionsURL     string `json:"interactionsUrl" doc:"Paste it where interactionsSetting says. Empty while server.public_url is unset."`
	NeedsPublicURL      bool   `json:"needsPublicUrl" doc:"server.public_url is unset or not reachable from the internet: Discord and Slack cannot call this server (edge case 13)."`
	PublicURLHelp       string `json:"publicUrlHelp,omitempty" doc:"What to do about it."`
	InteractionsSetting string `json:"interactionsSetting" doc:"Where the URL goes on the platform's side."`
	Scopes              string `json:"scopes" doc:"What the app needs, in the platform's words."`
	MaxText             int    `json:"maxText"`
	Running             bool   `json:"running"`
	CommandPrefix       string `json:"commandPrefix" doc:"What people type before a command's name there: / on Discord, /kild- on Slack. Empty while it does not answer."`
	AppManifest         string `json:"appManifest,omitempty" doc:"Slack: the app manifest with every command, its description and the interactions URL, to paste into the app (App Manifest)."`
	Error               string `json:"error,omitempty" doc:"Why it does not answer, when not running."`
}

// ChatOverview is everything Settings › Chat shows.
type ChatOverview struct {
	Instances []ChatInstance      `json:"instances"`
	Broken    []chatops.Broken    `json:"broken" doc:"Channels the bot cannot post in, with the platform's reason and the fix."`
	Refused   int64               `json:"refused" doc:"Interaction requests refused since start (bad signature or an old timestamp)."`
	Links     []*chatops.Identity `json:"links" doc:"Your linked chat accounts."`
}

func (s *Server) chatInstances(ctx context.Context) ([]ChatInstance, error) {
	insts, err := s.deploy.Components().Instances(ctx, chatops.Kind)
	if err != nil {
		return nil, err
	}
	base := s.publicURL()
	out := make([]ChatInstance, 0, len(insts))
	for _, in := range insts {
		v := ChatInstance{ID: in.ID, Name: in.Name, Component: in.Component, Platform: strings.TrimPrefix(in.Component, "chat/")}
		switch {
		case base == "":
			v.NeedsPublicURL = true
			v.PublicURLHelp = "server.public_url is not set, so there is no address for Discord or Slack to call. Set it in Settings › Server › Public URL, or run: kild config set server.public_url https://kild.example.com"
		case !isPublicURL(base):
			v.NeedsPublicURL = true
			v.PublicURLHelp = base + " is a private address, so Discord and Slack cannot reach it. Publish Kild on a public name (Settings › Publishing) and set server.public_url to it."
		case strings.HasPrefix(base, "http://"):
			v.NeedsPublicURL = true
			v.PublicURLHelp = base + " has no certificate, and Discord and Slack only call https addresses. Publish Kild with one (Settings › Publishing) and set server.public_url to its https:// address."
		}
		if base != "" {
			v.InteractionsURL = base + "/v1/chat/" + url.PathEscape(in.ID) + "/interactions"
		}
		c, err := chatComps{s}.Chat(in.ID)
		if err == nil {
			cctx, cancel := context.WithTimeout(ctx, chatops.SetCallTimeout.Get(s.cfg, config.Instance))
			res, cerr := c.GetCapabilities(cctx, connect.NewRequest(&chatv1.GetCapabilitiesRequest{InteractionsUrl: v.InteractionsURL}))
			cancel()
			err = cerr
			if cerr == nil {
				cp := res.Msg.Capabilities
				v.Platform, v.InteractionsSetting, v.Scopes, v.MaxText, v.Running = cp.Platform, cp.InteractionsSetting, cp.Scopes, int(cp.MaxText), true
				v.CommandPrefix, v.AppManifest = cp.CommandPrefix, cp.AppManifest
			}
		}
		if err != nil {
			v.Error = "The component does not answer: " + err.Error() + ". Open it in Settings › Components to see its logs."
		}
		out = append(out, v)
	}
	return out, nil
}

// ChatSubscription is a project's chat channel: a notification channel of type chat.
type ChatSubscription struct {
	ID             string   `json:"id,omitempty" doc:"The notification channel id; empty on PUT for a new one."`
	Instance       string   `json:"instance" doc:"The chat/* instance whose bot posts."`
	Channel        string   `json:"channel" maxLength:"200" doc:"The platform's channel id (Discord: right-click the channel › Copy Channel ID; Slack: channel details › bottom, C…)."`
	ChannelName    string   `json:"channelName,omitempty" maxLength:"200"`
	Events         []string `json:"events,omitempty" maxItems:"200" doc:"Event patterns, as notification channels: * (default), alert.*, deployment.failed."`
	MinSeverity    string   `json:"minSeverity,omitempty" enum:"info,warning,critical" doc:"Default warning."`
	EnvironmentIDs []string `json:"environmentIds,omitempty" maxItems:"500" doc:"Only these environments (empty: all)."`
	Deployments    bool     `json:"deployments" doc:"Show each deployment as one message edited in place, with Approve, Reject, Roll back and View logs."`
	Enabled        bool     `json:"enabled"`
	Broken         string   `json:"broken,omitempty" doc:"Set when the bot cannot post there: what happened and the fix."`
	LastError      string   `json:"lastError,omitempty"`
}

func subOf(c *notify.NotificationChannel) ChatSubscription {
	return ChatSubscription{ID: c.ID, Instance: c.ChatInstance, Channel: c.ChatChannel, ChannelName: c.ChatChannelName, Events: c.Events,
		MinSeverity: string(c.MinSeverity), EnvironmentIDs: c.EnvironmentIDs, Deployments: c.ChatDeployments, Enabled: c.Enabled, LastError: c.LastError}
}

func (s *Server) chatSubs(ctx context.Context, projectID string) ([]ChatSubscription, error) {
	chans, err := s.p2.notify.Channels(ctx, notify.ScopeProject, projectID)
	if err != nil {
		return nil, err
	}
	broken, err := s.chatops.BrokenChannels(ctx)
	if err != nil {
		return nil, err
	}
	out := []ChatSubscription{}
	for _, c := range chans {
		if c.Type != notify.TypeChat {
			continue
		}
		v := subOf(c)
		for _, b := range broken {
			if b.Instance == c.ChatInstance && b.Channel == c.ChatChannel {
				v.Broken = b.Error
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) registerChat() {
	s.initChat()
	tags := []string{"Chat"}

	s.mux.HandleFunc("POST /v1/chat/{instance}/interactions", s.serveChatIngest)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "chat-interactions", Method: http.MethodPost, Path: "/v1/chat/{instance}/interactions", Tags: tags,
		Summary: "Chat platform interactions (Discord, Slack)", Security: public,
		Description: "Public: Discord's Interactions Endpoint URL and Slack's Request URL for slash commands and interactivity. The chat/* component checks the platform's signature " +
			"(Discord Ed25519, Slack HMAC with a five-minute window, chat.signature.window) before anything is parsed and answers at once: a PING, Slack's URL verification, " +
			"suggestions for a Discord command being filled in (what the linked user can see, within chat.suggest.wait), " +
			"or a deferred acknowledgement; the command then runs as the linked Kild user and answers through the reply token. Refused requests get 401 and are counted. " +
			"Bodies over chat.ingest.max_bytes get 413.",
		Parameters: []*huma.Param{{Name: "instance", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}}},
		Responses: map[string]*huma.Response{"200": {Description: "The platform's acknowledgement"}, "401": {Description: "Bad signature or a timestamp out of the window"},
			"404": {Description: "No such chat instance, or flags.chat is off"}, "413": {Description: "Too large"}}})

	huma.Register(s.api, huma.Operation{OperationID: "get-chat", Method: http.MethodGet, Path: "/v1/chat", Tags: tags,
		Summary: "Chat instances, broken channels and your links",
		Description: "Each chat/* instance with its interactions URL, the scopes its app needs and where the URL goes (instances and broken channels: admins only). " +
			"needsPublicUrl says Discord and Slack cannot reach this server yet, with the fix."},
		func(ctx context.Context, _ *empty) (*struct{ Body ChatOverview }, error) {
			if err := s.chatOn(); err != nil {
				return nil, err
			}
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := ChatOverview{Instances: []ChatInstance{}, Broken: []chatops.Broken{}}
			if s.admin(ctx) == nil {
				if out.Instances, err = s.chatInstances(ctx); err != nil {
					return nil, s.fail(err)
				}
				if out.Broken, err = s.chatops.BrokenChannels(ctx); err != nil {
					return nil, s.fail(err)
				}
				out.Refused = s.chatops.Refused()
			}
			if out.Links, err = s.chatops.Links(ctx, p.User.ID); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body ChatOverview }{out}, nil
		})

	type testIn struct {
		ID   string `path:"id"`
		Body struct {
			Channel string `json:"channel,omitempty" maxLength:"200" doc:"Also post a test message in this channel id."`
		}
	}
	type testOut struct {
		Body struct {
			Ok        bool   `json:"ok"`
			Message   string `json:"message" doc:"What happened, and the fix when it failed."`
			BotName   string `json:"botName,omitempty"`
			TeamName  string `json:"teamName,omitempty"`
			MessageID string `json:"messageId,omitempty" doc:"The test message, when a channel was given."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "test-chat-instance", Method: http.MethodPost, Path: "/v1/chat/instances/{id}/test", Tags: tags,
		Summary:     "Check a chat instance's credentials, optionally posting a test message",
		Description: "Asks the platform whether the bot's credentials work (Discord also registers its commands, such as /status and /deploy). With channel, posts a test message there. Admins only."},
		func(ctx context.Context, in *testIn) (*testOut, error) {
			if err := s.chatOn(); err != nil {
				return nil, err
			}
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			c, err := chatComps{s}.Chat(in.ID)
			if err != nil {
				return nil, problem(http.StatusNotFound, "not_found", "No such chat instance", "No chat/* instance "+in.ID+" runs. Add one in Settings › Components.")
			}
			url := ""
			if base := s.publicURL(); base != "" {
				url = base + "/v1/chat/" + in.ID + "/interactions"
			}
			v, err := c.Validate(ctx, connect.NewRequest(&chatv1.ValidateRequest{InteractionsUrl: url}))
			if err != nil {
				return nil, problem(http.StatusBadGateway, "component_error", "The chat component failed", err.Error())
			}
			out := &testOut{}
			out.Body.Ok, out.Body.Message, out.Body.BotName, out.Body.TeamName = v.Msg.Ok, v.Msg.Message, v.Msg.BotName, v.Msg.TeamName
			if v.Msg.Ok && in.Body.Channel != "" {
				p, _ := me(ctx)
				id, err := s.chatops.Post(ctx, in.ID, in.Body.Channel, &chatv1.Message{Title: "Test message from Kild", Severity: "success",
					Text: "If you can read this, Kild can post here. Sent by " + p.User.Name + " from Settings › Chat."})
				if err != nil {
					out.Body.Ok, out.Body.Message = false, "The credentials work, but posting in "+in.Body.Channel+" failed: "+err.Error()
				}
				out.Body.MessageID = id
			}
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-chat-links", Method: http.MethodGet, Path: "/v1/chat/links", Tags: tags,
		Summary: "Linked chat accounts", Description: "Yours; with all=true every user's (admins only)."},
		func(ctx context.Context, in *struct {
			All bool `query:"all"`
		}) (*struct{ Body []*chatops.Identity }, error) {
			if err := s.chatOn(); err != nil {
				return nil, err
			}
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			uid := p.User.ID
			if in.All {
				if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
					return nil, s.fail(err)
				}
				uid = ""
			}
			l, err := s.chatops.Links(ctx, uid)
			if err != nil {
				return nil, s.fail(err)
			}
			if uid == "" {
				names := map[string]string{}
				for _, id := range l {
					if _, ok := names[id.UserID]; !ok {
						if u, err := s.st.GetUser(ctx, id.UserID); err == nil {
							names[id.UserID] = u.Name
						}
					}
					id.UserName = names[id.UserID]
				}
			}
			return &struct{ Body []*chatops.Identity }{l}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "unlink-chat-account", Method: http.MethodDelete, Path: "/v1/chat/links/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Unlink a chat account", Description: "Your own, or anyone's for admins. Its commands stop running as the Kild user at once. Audited."},
		func(ctx context.Context, in *idPath) (*empty, error) {
			if err := s.chatOn(); err != nil {
				return nil, err
			}
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			id, err := s.chatops.Identity(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if id.UserID != p.User.ID {
				if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
					return nil, s.fail(err)
				}
			}
			return nil, s.fail(s.chatops.Unlink(ctx, id))
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-chat-link", Method: http.MethodGet, Path: "/v1/chat/link", Tags: tags,
		Summary: "Show a waiting chat link",
		Description: "For the confirmation page: which chat account asks, from which server or workspace. Binds nothing: confirming does (POST /v1/chat/link/confirm). " +
			"Signed-in browser sessions only."},
		func(ctx context.Context, in *struct {
			Token string `query:"token" required:"true"`
		}) (*struct{ Body *chatops.LinkView }, error) {
			if err := s.chatOn(); err != nil {
				return nil, err
			}
			if _, err := s.chatSession(ctx); err != nil {
				return nil, err
			}
			v, err := s.chatops.ViewLink(ctx, in.Token)
			if err != nil {
				return nil, s.chatLinkFail(err)
			}
			return &struct{ Body *chatops.LinkView }{v}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "confirm-chat-link", Method: http.MethodPost, Path: "/v1/chat/link/confirm", Tags: tags,
		Summary: "Link a chat account to you",
		Description: "Binds the chat account that ran the link command to the signed-in user, once: the link is used up. A chat account already linked to someone else is refused " +
			"until it runs the unlink command. Signed-in browser sessions only (an API token cannot link). Audited."},
		func(ctx context.Context, in *struct {
			Body struct {
				Token string `json:"token" maxLength:"200"`
			}
		}) (*struct{ Body *chatops.Identity }, error) {
			if err := s.chatOn(); err != nil {
				return nil, err
			}
			p, err := s.chatSession(ctx)
			if err != nil {
				return nil, err
			}
			id, err := s.chatops.ConfirmLink(ctx, p.User, in.Body.Token)
			if err != nil {
				return nil, s.chatLinkFail(err)
			}
			return &struct{ Body *chatops.Identity }{id}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-chat-subscriptions", Method: http.MethodGet, Path: "/v1/projects/{id}/chat/subscriptions", Tags: tags,
		Summary:     "A project's chat channels",
		Description: "The project's notification channels of type chat: where its notifications and deployments are announced. A subscription decides what a channel hears, never what anyone may do."},
		func(ctx context.Context, in *idPath) (*struct{ Body []ChatSubscription }, error) {
			if err := s.chatOn(); err != nil {
				return nil, err
			}
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			l, err := s.chatSubs(ctx, in.ID)
			return &struct{ Body []ChatSubscription }{l}, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "put-chat-subscriptions", Method: http.MethodPut, Path: "/v1/projects/{id}/chat/subscriptions", Tags: tags,
		Summary: "Replace a project's chat channels",
		Description: "The project's chat notification channels become exactly the list: entries with an id are updated, new ones created, missing ones deleted. " +
			"Other channel types are untouched. Needs manage rights on the project. Audited as notification channel changes."},
		func(ctx context.Context, in *struct {
			ID   string `path:"id"`
			Body struct {
				Subscriptions []ChatSubscription `json:"subscriptions" maxItems:"100"`
			}
		}) (*struct{ Body []ChatSubscription }, error) {
			if err := s.chatOn(); err != nil {
				return nil, err
			}
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Manage, in.ID); err != nil {
				return nil, s.fail(err)
			}
			if err := s.putChatSubs(ctx, in.ID, in.Body.Subscriptions); err != nil {
				return nil, s.fail(err)
			}
			l, err := s.chatSubs(ctx, in.ID)
			return &struct{ Body []ChatSubscription }{l}, s.fail(err)
		})
}

// chatSession: linking needs a person at a browser, not an API token.
func (s *Server) chatSession(ctx context.Context) (*auth.Principal, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, s.fail(err)
	}
	if p.Session == nil {
		return nil, problem(http.StatusForbidden, "session_required", "Sign in in the browser",
			"Linking a chat account needs you signed in to the Kild dashboard, not an API token. Open the link from chat in your browser.")
	}
	return p, nil
}

func (s *Server) chatLinkFail(err error) error {
	switch {
	case errors.Is(err, chatops.ErrLinkGone):
		return problem(http.StatusNotFound, "link_gone", "This link expired or was used", "Run "+chatops.LinkCommand+" in chat again for a new one-time link.")
	case errors.Is(err, chatops.ErrAlreadyLinked):
		return problem(http.StatusConflict, "already_linked", "That chat account is linked to someone else",
			"One chat account links to one Kild account. Its owner runs the unlink command (/unlink on Discord, /kild-unlink on Slack) in chat first (or an admin unlinks it in Settings › Chat).")
	}
	return s.fail(err)
}

// putChatSubs makes the project's chat channels exactly subs.
func (s *Server) putChatSubs(ctx context.Context, projectID string, subs []ChatSubscription) error {
	n := s.p2.notify
	have, err := n.Channels(ctx, notify.ScopeProject, projectID)
	if err != nil {
		return err
	}
	insts, err := s.deploy.Components().Instances(ctx, chatops.Kind)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	seen := map[string]bool{}
	for _, sub := range subs {
		sub.Channel = strings.TrimSpace(sub.Channel)
		if !slices.ContainsFunc(insts, func(i *domain.ComponentInstance) bool { return i.ID == sub.Instance }) {
			return fmt.Errorf("%w: no chat instance %q: add a Discord or Slack component in Settings › Components first", store.ErrInvalid, sub.Instance)
		}
		k := sub.Instance + "|" + sub.Channel
		if seen[k] {
			return fmt.Errorf("%w: channel %s is listed twice for the same bot", store.ErrInvalid, sub.Channel)
		}
		seen[k] = true
		if err := s.checkChannelEnvs(ctx, notify.ScopeProject, projectID, &sub.EnvironmentIDs); err != nil {
			return err
		}
		name := sub.ChannelName
		if name == "" {
			name = sub.Channel
		}
		chName := "#" + strings.TrimPrefix(name, "#") + " (chat)"
		sev := notify.Severity(sub.MinSeverity)
		in := notify.NotificationChannelInput{Name: &chName, Enabled: &sub.Enabled, ChatInstance: &sub.Instance, ChatChannel: &sub.Channel,
			ChatChannelName: &sub.ChannelName, ChatDeployments: &sub.Deployments, EnvironmentIDs: &sub.EnvironmentIDs}
		if len(sub.Events) > 0 {
			in.Events = &sub.Events
		}
		if sev != "" {
			in.MinSeverity = &sev
		}
		if sub.ID != "" && slices.ContainsFunc(have, func(c *notify.NotificationChannel) bool { return c.ID == sub.ID && c.Type == notify.TypeChat }) {
			if _, err := n.UpdateChannel(ctx, sub.ID, in); err != nil {
				return err
			}
			keep[sub.ID] = true
			continue
		}
		typ := notify.TypeChat
		in.Type = &typ
		c, err := n.CreateChannel(ctx, notify.ScopeProject, projectID, in)
		if err != nil {
			return err
		}
		keep[c.ID] = true
	}
	for _, c := range have {
		if c.Type == notify.TypeChat && !keep[c.ID] {
			if err := n.DeleteChannel(ctx, c.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
