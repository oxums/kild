package api

// The component index (D362, core/component/index): browse what others
// publish, install it after reading its permissions, update, pin. Admins only,
// as for every component. Uninstalling is DELETE /v1/component-packages/{file}.

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/component/index"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// indexEvents are the notifications of the index, by index.Notice's kind.
var indexEvents = map[string]string{"revoked": "component.revoked", "frozen": "component.index_frozen", "update_failed": "component.update_failed", "updated": "component.updated"}

func init() {
	for _, e := range []notify.EventType{
		{Name: "component.revoked", Title: "Installed component withdrawn", Description: "A version you run was revoked in its index: harmful, vulnerable or taken back.", Severity: notify.Critical},
		{Name: "component.index_frozen", Title: "Component index out of date", Description: "An index expired and no newer one arrived, so warnings may be missing.", Severity: notify.Warning},
		{Name: "component.update_failed", Title: "Component not updated", Description: "An automatic or interrupted update did not work and Kild went back.", Severity: notify.Warning},
		{Name: "component.updated", Title: "Component updated", Description: "An automatic update was installed.", Severity: notify.Info},
	} {
		e.Group = "Components"
		notify.RegisterEvent(e)
	}
}

// IndexRecords is the store as the component index sees it (index.Records).
type IndexRecords struct{ store.Store }

func (r IndexRecords) PutRecord(ctx context.Context, v index.Record) error {
	return r.Store.PutRecord(ctx, &store.Record{Kind: v.Kind, ID: v.ID, Scope: "instance", Data: v.Data})
}

func (r IndexRecords) GetRecord(ctx context.Context, kind, id string) (index.Record, error) {
	v, err := r.Store.GetRecord(ctx, kind, id)
	if err != nil {
		return index.Record{}, err
	}
	return index.Record{Kind: v.Kind, ID: v.ID, Data: v.Data}, nil
}

func (r IndexRecords) ListRecords(ctx context.Context, kind, after string) ([]index.Record, string, error) {
	l, err := r.Store.ListRecords(ctx, store.RecordFilter{Kind: kind}, store.Page{After: after})
	out := make([]index.Record, len(l.Items))
	for i, v := range l.Items {
		out[i] = index.Record{Kind: v.Kind, ID: v.ID, Data: v.Data}
	}
	return out, l.Next, err
}

func (s *Server) newIndex() *index.Service {
	return index.New(index.Options{Store: IndexRecords{s.st}, Config: s.cfg, Host: s.host, Logger: s.log, Version: s.version,
		Changed: func(ctx context.Context, op *index.Operation) {
			s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicInstance, "component.index", "index", op))
		},
		Notify: func(ctx context.Context, n index.Notice) {
			sev := notify.Warning
			if n.Critical {
				sev = notify.Critical
			} else if n.Kind == "updated" {
				sev = notify.Info
			}
			if err := (lazyNotify{s}).Send(ctx, notify.Notification{Event: indexEvents[n.Kind], Severity: sev, Title: n.Title, Body: n.Body, Link: "/components/browse"}); err != nil {
				s.log.Warn("notify about the component index", "err", err)
			}
		},
		Audit: func(ctx context.Context, action, id string, before, after any) {
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: action, TargetKind: "component", TargetID: id, TargetName: id, Before: before, After: after})
		},
		Seal: func(ctx context.Context, plain []byte) (string, error) {
			return s.st.Sealer().Seal(ctx, s.st, secrets.Instance, "component.index.before", plain)
		},
		Open: func(ctx context.Context, sealed string) ([]byte, error) {
			return s.st.Sealer().Open(ctx, s.st, "component.index.before", sealed)
		}})
}

// indexAdmin lets admins through while the feature is on.
func (s *Server) indexAdmin(ctx context.Context) error {
	if err := s.admin(ctx); err != nil {
		return s.fail(err)
	}
	if s.compIndex == nil {
		return problem(http.StatusNotFound, "no_components", "No components here", "This server runs without a component host, so there is nothing to install into.")
	}
	if !index.Flag.On(s.cfg, config.Instance) {
		return problem(http.StatusNotFound, "feature_off", "The component index is turned off", "An admin turned flags.component-index off. Turn it on: kild config set flags.component-index true.")
	}
	return nil
}

// IndexInstallBody is what to install.
type IndexInstallBody struct {
	Index       string `json:"index,omitempty" doc:"The index to install from. Needed when several offer the id."`
	Version     string `json:"version,omitempty" doc:"Empty: the latest that runs here."`
	Consent     string `json:"consent,omitempty" doc:"The version's consent value: it stands for the package, the key and the permissions you were shown. When any of them changed since, the answer is 409 review_again."`
	AcceptStale bool   `json:"acceptStale,omitempty" doc:"Install although the index may be frozen (409 index_frozen)."`
}

// IndexPinBody pins or unpins.
type IndexPinBody struct {
	Pinned bool `json:"pinned"`
}

func (s *Server) registerIndex() {
	if s.host != nil {
		s.compIndex = s.newIndex()
	}
	tags := []string{"Components"}
	huma.Register(s.api, huma.Operation{OperationID: "list-component-index", Method: http.MethodGet, Path: "/v1/component-index", Tags: tags,
		Summary: "Browse the component index", Description: "Every component of every index in component.index.urls, with what fits this server, what is installed and what has an update. Opens no connection: it is the list as last read, and sources says how old that is. Changes arrive live as component.index events."},
		func(ctx context.Context, _ *empty) (*struct{ Body index.List }, error) {
			if err := s.indexAdmin(ctx); err != nil {
				return nil, err
			}
			l, err := s.compIndex.List(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body index.List }{l}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "refresh-component-index", Method: http.MethodPost, Path: "/v1/component-index/refresh", Tags: tags,
		Summary: "Read the indexes again", Description: "Downloads and verifies every index now. One that cannot be read or is refused keeps its last list; sources[].error says why."},
		func(ctx context.Context, _ *empty) (*struct{ Body index.List }, error) {
			if err := s.indexAdmin(ctx); err != nil {
				return nil, err
			}
			s.compIndex.Refresh(ctx)
			l, err := s.compIndex.List(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body index.List }{l}, nil
		})

	type getIn struct {
		Kind  string `path:"kind" doc:"The part of the id before the slash, e.g. e."`
		Name  string `path:"name" doc:"The part after it, e.g. hello."`
		Index string `query:"index" doc:"Which index, when several offer the id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-component-index-entry", Method: http.MethodGet, Path: "/v1/component-index/{kind}/{name}", Tags: tags,
		Summary: "One component of the index", Description: "Its readme and every version with its permissions, what changed and whether it runs here."},
		func(ctx context.Context, in *getIn) (*struct{ Body index.Detail }, error) {
			if err := s.indexAdmin(ctx); err != nil {
				return nil, err
			}
			d, err := s.compIndex.Get(ctx, in.Kind+"/"+in.Name, in.Index)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body index.Detail }{d}, nil
		})

	type installIn struct {
		Kind string `path:"kind"`
		Name string `path:"name"`
		Body IndexInstallBody
	}
	huma.Register(s.api, huma.Operation{OperationID: "install-component-index-entry", Method: http.MethodPost, Path: "/v1/component-index/{kind}/{name}/install", Tags: tags,
		Summary: "Install or update from the index", DefaultStatus: http.StatusAccepted,
		Description: "Starts it and answers at once; progress arrives as component.index events and in the item's operation. The package is downloaded to quarantine, its checksum, signature, id, version and permissions are checked, and only then it is put in place. An update restarts the component's instances; if they do not serve again, Kild goes back to the version before. One installation per component at a time (409)."},
		func(ctx context.Context, in *installIn) (*struct{ Body index.Operation }, error) {
			if err := s.indexAdmin(ctx); err != nil {
				return nil, err
			}
			op, err := s.compIndex.Install(ctx, in.Kind+"/"+in.Name, index.Request{Index: in.Body.Index, Version: in.Body.Version, Consent: in.Body.Consent, AcceptStale: in.Body.AcceptStale})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body index.Operation }{op}, nil
		})

	type cancelIn struct {
		Kind string `path:"kind"`
		Name string `path:"name"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "cancel-component-index-install", Method: http.MethodDelete, Path: "/v1/component-index/{kind}/{name}/install", Tags: tags,
		Summary: "Cancel a download", Description: "Only while it downloads (409 after that): nothing was changed yet.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *cancelIn) (*struct{}, error) {
			if err := s.indexAdmin(ctx); err != nil {
				return nil, err
			}
			if err := s.compIndex.Cancel(in.Kind + "/" + in.Name); err != nil {
				return nil, s.fail(err)
			}
			return nil, nil
		})

	type pinIn struct {
		Kind string `path:"kind"`
		Name string `path:"name"`
		Body IndexPinBody
	}
	huma.Register(s.api, huma.Operation{OperationID: "pin-component-index-entry", Method: http.MethodPut, Path: "/v1/component-index/{kind}/{name}/pin", Tags: tags,
		Summary: "Pin the installed version", Description: "A pinned component is never updated automatically. You can still update it yourself.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *pinIn) (*struct{}, error) {
			if err := s.indexAdmin(ctx); err != nil {
				return nil, err
			}
			id := in.Kind + "/" + in.Name
			if err := s.compIndex.Pin(ctx, id, in.Body.Pinned); err != nil {
				return nil, s.fail(err)
			}
			action := map[bool]string{true: "component.index.pinned", false: "component.index.unpinned"}[in.Body.Pinned]
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: action, TargetKind: "component", TargetID: id, TargetName: id})
			return nil, nil
		})
}
