// Package kit is what every chat/* component shares: the Platform interface
// a platform package implements, the ConnectRPC handler that turns it into
// the kild.chat.v1 contract, the length limits every message is cut to, the
// signature helpers and the HTTP helper that turns platform answers into
// errors that say what happened, why and the fix.
package kit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"

	"connectrpc.com/connect"

	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
	"github.com/lu2000luk/kild/gen/kild/chat/v1/chatv1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

// Platform is one chat platform's API.
type Platform interface {
	Caps() *chatv1.Capabilities
	Validate(ctx context.Context, interactionsURL string) *chatv1.ValidateResponse
	// Ingest verifies the request's signature before it parses anything.
	Ingest(ctx context.Context, r *chatv1.IngestRequest) *chatv1.IngestResponse
	Send(ctx context.Context, channel string, m *chatv1.Message) (string, error)
	Update(ctx context.Context, channel, id string, m *chatv1.Message) error
	Respond(ctx context.Context, token string, m *chatv1.Message, private, replace bool) error
}

// Chooser is a Platform that suggests values while someone fills in a command.
type Chooser interface {
	// Choices is the platform's answer to a "suggest" interaction, cut to what it shows.
	Choices(list []*chatv1.Choice) (contentType string, body []byte)
}

// Manifester is a Platform whose commands an admin sets up by pasting a file.
type Manifester interface {
	Manifest(interactionsURL string) string
}

// New builds a platform from an instance config.
type New func(raw json.RawMessage) (Platform, error)

// Spec describes a platform component.
type Spec struct {
	ID, DisplayName, Description, Icon string
	Schema                             []byte
	New                                New
	// Fake: the config carries sim.Chaos under "chaos", applied on every Configure.
	Fake bool
}

// Plugin is the sdk.Factory of a platform component.
func Plugin(s Spec) sdk.Factory {
	return func(env *sdk.Env) (*sdk.Plugin, error) {
		h := &Handler{}
		chaos := sim.NewChaotic(env)
		pl := &sdk.Plugin{
			Info: sdk.Info{ID: s.ID, Kind: "chat", Version: "0.1.0", DisplayName: s.DisplayName, Icon: s.Icon, Description: s.Description,
				Contracts: map[string][]string{"chat": {"1.0"}}, InstanceSchema: s.Schema, ConfigVersion: 1, LiveReload: true},
			Configure: func(_ context.Context, raw json.RawMessage) error {
				p, err := s.New(raw)
				if err != nil {
					return err
				}
				h.Set(p)
				if s.Fake {
					c, _ := sdk.Decode[struct {
						Chaos sim.Chaos `json:"chaos"`
					}](raw)
					chaos.Apply(c.Chaos)
				}
				return nil
			},
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(chatv1connect.NewChatServiceHandler(h, opts...))
			},
			Test: func(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
				p, err := s.New(raw)
				if err != nil {
					return &componentv1.TestConfigResponse{Message: err.Error()}
				}
				v := p.Validate(ctx, "")
				return &componentv1.TestConfigResponse{Ok: v.Ok, Message: v.Message}
			},
		}
		pl.CheckOnConfigure = !s.Fake // a bad token or application id is an error at start, not a silent bot (Validate also registers the commands)
		if s.Fake {
			pl.Health, pl.Close = chaos.Health, chaos.Stop
		}
		return pl, nil
	}
}

// Handler serves kild.chat.v1 over the configured Platform.
type Handler struct {
	mu sync.RWMutex
	p  Platform
}

// Set swaps the platform (Configure).
func (h *Handler) Set(p Platform) {
	h.mu.Lock()
	h.p = p
	h.mu.Unlock()
}

func (h *Handler) get() (Platform, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.p == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the chat component is not configured yet: save its settings first"))
	}
	return h.p, nil
}

var _ chatv1connect.ChatServiceHandler = (*Handler)(nil)

func (h *Handler) GetCapabilities(_ context.Context, r *connect.Request[chatv1.GetCapabilitiesRequest]) (*connect.Response[chatv1.GetCapabilitiesResponse], error) {
	p, err := h.get()
	if err != nil {
		return nil, err
	}
	c := p.Caps()
	if m, ok := p.(Manifester); ok && r.Msg.InteractionsUrl != "" {
		c.AppManifest = m.Manifest(r.Msg.InteractionsUrl)
	}
	return connect.NewResponse(&chatv1.GetCapabilitiesResponse{Capabilities: c}), nil
}

func (h *Handler) Validate(ctx context.Context, r *connect.Request[chatv1.ValidateRequest]) (*connect.Response[chatv1.ValidateResponse], error) {
	p, err := h.get()
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(p.Validate(ctx, r.Msg.InteractionsUrl)), nil
}

func (h *Handler) Ingest(ctx context.Context, r *connect.Request[chatv1.IngestRequest]) (*connect.Response[chatv1.IngestResponse], error) {
	p, err := h.get()
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(p.Ingest(ctx, r.Msg)), nil
}

func (h *Handler) Choices(_ context.Context, r *connect.Request[chatv1.ChoicesRequest]) (*connect.Response[chatv1.ChoicesResponse], error) {
	p, err := h.get()
	if err != nil {
		return nil, err
	}
	c, ok := p.(Chooser)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("this chat platform shows no suggestions while a command is filled in"))
	}
	ct, body := c.Choices(r.Msg.Choices)
	return connect.NewResponse(&chatv1.ChoicesResponse{ContentType: ct, Body: body}), nil
}

func (h *Handler) Send(ctx context.Context, r *connect.Request[chatv1.SendRequest]) (*connect.Response[chatv1.SendResponse], error) {
	p, err := h.get()
	if err != nil {
		return nil, err
	}
	if r.Msg.ChannelId == "" || r.Msg.Message == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("channel_id and message are required"))
	}
	id, err := p.Send(ctx, r.Msg.ChannelId, Fit(p.Caps(), r.Msg.Message))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&chatv1.SendResponse{MessageId: id}), nil
}

func (h *Handler) Update(ctx context.Context, r *connect.Request[chatv1.UpdateRequest]) (*connect.Response[chatv1.UpdateResponse], error) {
	p, err := h.get()
	if err != nil {
		return nil, err
	}
	if r.Msg.ChannelId == "" || r.Msg.MessageId == "" || r.Msg.Message == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("channel_id, message_id and message are required"))
	}
	if err := p.Update(ctx, r.Msg.ChannelId, r.Msg.MessageId, Fit(p.Caps(), r.Msg.Message)); err != nil {
		return nil, err
	}
	return connect.NewResponse(&chatv1.UpdateResponse{}), nil
}

func (h *Handler) Respond(ctx context.Context, r *connect.Request[chatv1.RespondRequest]) (*connect.Response[chatv1.RespondResponse], error) {
	p, err := h.get()
	if err != nil {
		return nil, err
	}
	if r.Msg.ReplyToken == "" || r.Msg.Message == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("reply_token and message are required"))
	}
	if err := p.Respond(ctx, r.Msg.ReplyToken, Fit(p.Caps(), r.Msg.Message), r.Msg.Private, r.Msg.Replace); err != nil {
		return nil, err
	}
	return connect.NewResponse(&chatv1.RespondResponse{}), nil
}
