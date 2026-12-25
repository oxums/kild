package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

type noMachine struct{}

func (noMachine) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("machine nyc: %w", component.ErrNotFound)
}

// A machine that was removed from Kild is told from one that does not answer, through every layer in between.
func TestRemovedMachine(t *testing.T) {
	l := &Live{EnvironmentID: "env", svc: &Service{comps: &fakeComps{v: volumev1connect.NewVolumeServiceClient(&http.Client{Transport: noMachine{}}, "http://nyc")}},
		t: &target{res: &domain.Resource{}, bindings: map[string]string{deploy.KindVolume: "agent:dir"}}}
	for what, err := range map[string]error{"delete": l.DeleteVolume(t.Context(), "res_1"), "release": l.Release(t.Context(), "k", "w")} {
		if !errors.Is(err, component.ErrNotFound) || !strings.Contains(err.Error(), "machine nyc") || strings.Contains(err.Error(), "unavailable:") {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// The helper of a restore in a cluster runs as the service whose files it writes (D365).
func TestRunsAs(t *testing.T) {
	db := &domain.Resource{Kind: domain.KindDatabase, Spec: json.RawMessage(`{"config":{"runAsUser":" 999 "}}`), Volumes: []domain.VolumeAttachment{{Volume: "vol"}}}
	vol := &domain.Resource{Kind: domain.KindVolume}
	doc := &domain.Document{Resources: map[string]*domain.Resource{"db": db, "vol": vol, "web": {Kind: domain.KindService}, "alone": vol}}
	for id, want := range map[string]string{"db": "999", "vol": "999", "web": "", "alone": ""} {
		if got := runsAs(&target{doc: doc, resID: id, res: doc.Resources[id]}); got != want {
			t.Errorf("%s runs as %q, want %q", id, got, want)
		}
	}
}

type refusing struct {
	containerv1connect.ContainerServiceClient
}

func (refusing) Apply(context.Context, *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("exceeded quota"))
}

type oneVolume struct {
	volumev1connect.VolumeServiceClient
	holder string
}

func (v *oneVolume) Attach(_ context.Context, r *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	v.holder = r.Msg.WorkloadId
	return connect.NewResponse(&volumev1.AttachResponse{}), nil
}

func (v *oneVolume) Detach(_ context.Context, r *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	if v.holder == r.Msg.WorkloadId {
		v.holder = ""
	}
	return connect.NewResponse(&volumev1.DetachResponse{}), nil
}

// A backend that refuses the helper leaves nothing leased: the copy a backup reads could not be deleted.
func TestRefusedHelperGivesTheVolumeBack(t *testing.T) {
	v := &oneVolume{}
	if _, err := (&Service{}).startWorkload(t.Context(), refusing{}, v, "kbk-1", "alpine", nil, nil, "vol", "/data", "bak_1", "res_1", "", time.Second); err == nil {
		t.Fatal("no error")
	}
	if v.holder != "" {
		t.Errorf("still leased to %s", v.holder)
	}
}
