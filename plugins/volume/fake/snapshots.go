package fake

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"

	"connectrpc.com/connect"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	"github.com/lu2000luk/kild/plugins/volume/cow"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// withSnapshots wraps v/dir's plugin: the six snapshot calls go to a cow
// driver over the same root with the Copy backend (snapshots are full copies
// in <root>/.snapshots/), GetCapabilities adds snapshots, everything else is
// v/dir's. Volumes made by Clone and Restore are ordinary v/dir volumes.
// shortcut: the cow driver and v/dir lock separately, so a snapshot racing a
// Delete of the same volume can copy a half-removed tree; fine for a fake.
func withSnapshots(inner sdk.Factory, f *faults) sdk.Factory {
	return func(env *sdk.Env) (*sdk.Plugin, error) {
		p, err := inner(env)
		if err != nil {
			return nil, err
		}
		snaps := cow.NewDriver(cow.Options{ID: ID, Open: func(_ context.Context, _ *sdk.Env, c cow.Common, _ json.RawMessage) (cow.Backend, error) {
			return cow.Copy{Root: c.Root}, nil
		}}, env)
		configure, mount := p.Configure, p.Mount
		p.Info.Description = "Volumes kept in the component's state directory, with snapshots as full copies. For dev mode, UI work and tests."
		p.Configure = func(ctx context.Context, raw json.RawMessage) error {
			if err := configure(ctx, raw); err != nil {
				return err
			}
			if err := f.configure(raw); err != nil {
				return err
			}
			return snaps.Configure(ctx, raw) // same root rules as v/dir: root, else StateDir/volumes
		}
		p.Mount = func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			innerMux := http.NewServeMux()
			mount(innerMux, opts...)
			path, h := volumev1connect.NewVolumeServiceHandler(&snapshotter{Driver: snaps, inner: innerMux}, opts...)
			mux.Handle(path, innerMux)
			for _, proc := range []string{
				volumev1connect.VolumeServiceGetCapabilitiesProcedure,
				volumev1connect.VolumeServiceSnapshotProcedure,
				volumev1connect.VolumeServiceSnapshotGroupProcedure,
				volumev1connect.VolumeServiceListSnapshotsProcedure,
				volumev1connect.VolumeServiceDeleteSnapshotProcedure,
				volumev1connect.VolumeServiceCloneProcedure,
				volumev1connect.VolumeServiceRestoreProcedure,
			} {
				mux.Handle(proc, h) // exact paths win over the service prefix
			}
		}
		return p, nil
	}
}

// snapshotter serves the routed calls: snapshots from cow, capabilities from
// v/dir plus snapshots.
type snapshotter struct {
	*cow.Driver
	inner http.Handler
}

func (s *snapshotter) GetCapabilities(ctx context.Context, req *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	c := volumev1connect.NewVolumeServiceClient(handlerClient{s.inner}, "http://inner")
	res, err := c.GetCapabilities(ctx, req)
	if err != nil {
		return nil, err
	}
	res.Msg.Capabilities.Snapshots, res.Msg.Capabilities.SnapshotGroup = true, true
	return res, nil
}

func (s *snapshotter) Clone(ctx context.Context, req *connect.Request[volumev1.CloneRequest]) (*connect.Response[volumev1.CloneResponse], error) {
	if req.Msg.GetSpec().GetGroupId() != "" {
		return nil, errGroup
	}
	return s.Driver.Clone(ctx, req)
}

func (s *snapshotter) Restore(ctx context.Context, req *connect.Request[volumev1.RestoreRequest]) (*connect.Response[volumev1.RestoreResponse], error) {
	if req.Msg.GetSpec().GetGroupId() != "" {
		return nil, errGroup
	}
	return s.Driver.Restore(ctx, req)
}

var errGroup = connect.NewError(connect.CodeInvalidArgument, errors.New("v/fake makes volumes from snapshots outside size groups: restore without group_id, then join the group with SetVolumeGroup"))

// handlerClient sends requests straight to a handler, in process.
type handlerClient struct{ h http.Handler }

func (c handlerClient) Do(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	return w.Result(), nil
}
