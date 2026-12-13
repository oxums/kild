package conformance

import (
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
)

func builderClient(t *T) builderv1connect.BuilderServiceClient {
	c := t.Conn()
	return builderv1connect.NewBuilderServiceClient(c.HTTPClient, c.BaseURL)
}

func builderSource() *builderv1.Source {
	return &builderv1.Source{Kind: &builderv1.Source_Git{Git: &builderv1.GitSource{
		Url: "https://github.com/kild-dev/conformance-node-app.git", Ref: "refs/heads/main", Commit: "0123456789abcdef0123456789abcdef01234567"}}}
}

func builderRequest(t *T) *builderv1.BuildRequest {
	res, err := builderClient(t).Detect(t.Context(), connect.NewRequest(&builderv1.DetectRequest{Source: builderSource()}))
	t.Must(err, "Detect")
	return &builderv1.BuildRequest{BuildId: "conf-" + randID(), Source: builderSource(), Plan: res.Msg.Plan}
}

// builderRun drains a Build stream and returns its events and final error.
func builderRun(t *T, req *builderv1.BuildRequest) ([]*builderv1.BuildResponse, error) {
	stream, err := builderClient(t).Build(t.Context(), connect.NewRequest(req))
	t.Must(err, "Build")
	defer func() { _ = stream.Close() }()
	var evs []*builderv1.BuildResponse
	for stream.Receive() {
		evs = append(evs, stream.Msg())
	}
	return evs, stream.Err()
}

func init() {
	Register("builder",
		Scenario{Name: "capabilities", Description: "capabilities name at least one platform", Run: func(t *T) {
			res, err := builderClient(t).GetCapabilities(t.Context(), connect.NewRequest(&builderv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if len(res.Msg.Capabilities.GetPlatforms()) == 0 {
				t.Errorf("no platforms in capabilities: %v", res.Msg.Capabilities)
			}
		}},
		Scenario{Name: "validate", Description: "Validate accepts a good request and rejects one without a source, by JSON pointer", Run: func(t *T) {
			c := builderClient(t)
			res, err := c.Validate(t.Context(), connect.NewRequest(&builderv1.ValidateRequest{Request: builderRequest(t)}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("valid request rejected at %q: %s", e.Path, e.Message)
			}
			bad := builderRequest(t)
			bad.Source = nil
			res, err = c.Validate(t.Context(), connect.NewRequest(&builderv1.ValidateRequest{Request: bad}))
			t.Must(err, "Validate")
			errs := res.Msg.Diagnostics.GetErrors()
			if len(errs) == 0 {
				t.Fatalf("a request without a source was accepted")
			}
			if !strings.HasPrefix(errs[0].Path, "/source") {
				t.Errorf("error path %q should point at /source", errs[0].Path)
			}
		}},
		Scenario{Name: "detect", Description: "Detect proposes a plan with steps for a plain git source", Run: func(t *T) {
			res, err := builderClient(t).Detect(t.Context(), connect.NewRequest(&builderv1.DetectRequest{Source: builderSource()}))
			t.Must(err, "Detect")
			if res.Msg.Matched && len(res.Msg.Plan.GetSteps()) == 0 {
				t.Errorf("a matched plan has no steps")
			}
		}},
		Scenario{Name: "build", Description: "Build streams step events and ends with exactly one result, last", Run: func(t *T) {
			evs, err := builderRun(t, builderRequest(t))
			t.Must(err, "Build stream")
			results, started, finished := 0, 0, 0
			for i, ev := range evs {
				switch e := ev.Event.(type) {
				case *builderv1.BuildResponse_Result:
					results++
					if i != len(evs)-1 {
						t.Errorf("result is event %d of %d, want last", i+1, len(evs))
					}
					if e.Result.ImageRef == "" || !strings.HasPrefix(e.Result.Digest, "sha256:") {
						t.Errorf("result needs an image ref and a sha256 digest: %v", e.Result)
					}
				case *builderv1.BuildResponse_StepStarted:
					started++
				case *builderv1.BuildResponse_StepFinished:
					finished++
				}
			}
			if results != 1 {
				t.Errorf("got %d results, want exactly 1", results)
			}
			if started == 0 || started != finished {
				t.Errorf("%d steps started, %d finished", started, finished)
			}
		}},
		Scenario{Name: "cancel", Description: "Cancel ends a running build with CodeCanceled; cancelling nothing reports false", Run: func(t *T) {
			c := builderClient(t)
			idle, err := c.Cancel(t.Context(), connect.NewRequest(&builderv1.CancelRequest{BuildId: "conf-nothing-" + randID()}))
			t.Must(err, "Cancel")
			if idle.Msg.Cancelled {
				t.Errorf("cancelling an unknown build reported cancelled=true")
			}
			req := builderRequest(t)
			stream, err := c.Build(t.Context(), connect.NewRequest(req))
			t.Must(err, "Build")
			defer func() { _ = stream.Close() }()
			if !stream.Receive() {
				t.Fatalf("Build sent nothing: %v", stream.Err())
			}
			t.Eventually(10*time.Second, "Cancel never found the running build", func() bool {
				res, err := c.Cancel(t.Context(), connect.NewRequest(&builderv1.CancelRequest{BuildId: req.BuildId}))
				t.Must(err, "Cancel")
				return res.Msg.Cancelled
			})
			for stream.Receive() {
				if _, ok := stream.Msg().Event.(*builderv1.BuildResponse_Result); ok {
					return // finished before the cancel landed: allowed
				}
			}
			var ce *connect.Error
			if !errors.As(stream.Err(), &ce) || ce.Code() != connect.CodeCanceled {
				t.Errorf("cancelled build ended with %v, want CodeCanceled", stream.Err())
			}
		}},
		Scenario{Name: "survive-restart", Description: "after a restart the builder serves again and still builds", Run: func(t *T) {
			t.Restart()
			_, err := builderRun(t, builderRequest(t))
			t.Must(err, "Build after restart")
		}},
	)
}
