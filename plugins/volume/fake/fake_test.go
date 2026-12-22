package fake_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	"github.com/lu2000luk/kild/plugins/volume/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "volume", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// machine is one node with v/fake.
func machine(t *testing.T, cfg string) volumev1connect.VolumeServiceClient {
	t.Helper()
	p, err := fake.New(&sdk.Env{InstanceID: "v1", StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(t.Context(), []byte(cfg)); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return volumev1connect.NewVolumeServiceClient(srv.Client(), srv.URL)
}

// The switches that tests of the deploy engine break a move with.
func TestFaultsBreakTheNextCopies(t *testing.T) {
	src := machine(t, `{"minFreeGiB":0}`)
	if _, err := src.Create(t.Context(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: "v"}})); err != nil {
		t.Fatal(err)
	}
	move := func(dst volumev1connect.VolumeServiceClient) error {
		out, err := src.Export(t.Context(), connect.NewRequest(&volumev1.ExportRequest{VolumeId: "v"}))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = out.Close() }()
		in := dst.Import(t.Context())
		_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Start{Start: &volumev1.ImportStart{Spec: &volumev1.VolumeSpec{VolumeId: "v"}, Fence: 1}}})
		var sum *volumev1.TreeSum
		for out.Receive() {
			if d := out.Msg().Data; len(d) > 0 {
				_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Data{Data: d}})
			}
			sum = out.Msg().Sum
		}
		if out.Err() != nil {
			t.Fatal(out.Err())
		}
		_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_End{End: &volumev1.ImportEnd{Complete: true, Sum: sum}}})
		_, err = in.CloseAndReceive()
		return err
	}
	dst := machine(t, `{"minFreeGiB":0,"failImports":1,"wrongSums":1}`)
	for i, want := range []connect.Code{connect.CodeAborted, connect.CodeDataLoss, 0} {
		err := move(dst)
		if want == 0 && err != nil || want != 0 && connect.CodeOf(err) != want {
			t.Fatalf("copy %d: got %v, want %v", i+1, err, want)
		}
		v, err := dst.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: "v"}))
		if err != nil || !v.Msg.Volume.Closed || v.Msg.Volume.Arriving != (want != 0) {
			t.Fatalf("after copy %d: %v, %v", i+1, v, err)
		}
	}
	always := machine(t, `{"minFreeGiB":0,"wrongSums":-1}`)
	for range 3 {
		if err := move(always); connect.CodeOf(err) != connect.CodeDataLoss {
			t.Fatalf("got %v, want DataLoss each time", err)
		}
	}
}
