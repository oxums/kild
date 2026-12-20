package conformance

import (
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
)

func builderClient(t *T) builderv1connect.BuilderServiceClient {
	c := t.Conn()
	return builderv1connect.NewBuilderServiceClient(c.HTTPClient, c.BaseURL)
}

// The source real builders build. The defaults suit the fakes; point them at a
// small public repository the builder fits to test a real one.
var (
	setBuilderGitURL = config.NewString("conformance.builder.git_url", "https://github.com/kild-dev/conformance-node-app.git",
		config.Desc("Conformance: builder source", "Git repository the builder suite detects and builds."))
	setBuilderGitRef = config.NewString("conformance.builder.git_ref", "refs/heads/main",
		config.Desc("Conformance: builder ref", "Ref of the builder suite's repository."))
	setBuilderCommit = config.NewString("conformance.builder.git_commit", "0123456789abcdef0123456789abcdef01234567",
		config.Desc("Conformance: builder commit", "Commit of the builder suite's repository; empty builds the ref's head."))
	setBuilderRootDir = config.NewString("conformance.builder.root_dir", "",
		config.Desc("Conformance: builder root directory", "Folder inside the repository the builder suite builds."))
	setBuilderImageRef = config.NewString("conformance.builder.image_ref", "",
		config.Desc("Conformance: builder image", "Where the builder suite pushes (a tag is appended per build); empty: the builder's default."))
)

func builderSource(t *T) *builderv1.Source {
	s := t.tg.settings
	return &builderv1.Source{RootDir: setBuilderRootDir.Get(s, config.Instance), Kind: &builderv1.Source_Git{Git: &builderv1.GitSource{
		Url: setBuilderGitURL.Get(s, config.Instance), Ref: setBuilderGitRef.Get(s, config.Instance), Commit: setBuilderCommit.Get(s, config.Instance)}}}
}

func builderRequest(t *T) *builderv1.BuildRequest {
	res, err := builderClient(t).Detect(t.Context(), connect.NewRequest(&builderv1.DetectRequest{Source: builderSource(t)}))
	t.Must(err, "Detect")
	id := "conf-" + randID()
	ref := setBuilderImageRef.Get(t.tg.settings, config.Instance)
	if ref != "" {
		ref += ":" + id
	}
	return &builderv1.BuildRequest{BuildId: id, Source: builderSource(t), Plan: res.Msg.Plan, ImageRef: ref}
}

// builderResult is the stream's only result, or fails the scenario.
func builderResult(t *T, evs []*builderv1.BuildResponse) *builderv1.BuildResult {
	var out *builderv1.BuildResult
	for _, ev := range evs {
		if r := ev.GetResult(); r != nil {
			if out != nil {
				t.Fatalf("more than one result")
			}
			out = r
		}
	}
	if out == nil {
		t.Fatalf("no result in %d events", len(evs))
	}
	return out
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
			res, err := builderClient(t).Detect(t.Context(), connect.NewRequest(&builderv1.DetectRequest{Source: builderSource(t)}))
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
					for _, bi := range e.Result.BaseImages { // optional (D204); when given, well formed
						if bi.Ref == "" || bi.Digest != "" && !strings.HasPrefix(bi.Digest, "sha256:") {
							t.Errorf("base_images entries need a ref, and a digest only as sha256:…: %v", bi)
						}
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
		Scenario{Name: "reattach", Description: "a second Build with the id of a running or finished build attaches to it instead of building again", Run: func(t *T) {
			req := builderRequest(t)
			c := builderClient(t)
			first, err := c.Build(t.Context(), connect.NewRequest(req))
			t.Must(err, "Build")
			defer func() { _ = first.Close() }()
			if !first.Receive() {
				t.Fatalf("Build sent nothing: %v", first.Err())
			}
			joined, err := builderRun(t, req) // attaches while the first stream is still open
			t.Must(err, "attached Build")
			for first.Receive() {
			}
			t.Must(first.Err(), "first Build stream")
			a := builderResult(t, joined)
			again, err := builderRun(t, req) // finished: the stored result comes back
			t.Must(err, "Build of a finished id")
			b := builderResult(t, again)
			if a.Digest != b.Digest || a.ImageRef != b.ImageRef {
				t.Errorf("reattaching gave %s %s, the build gave %s %s", b.ImageRef, b.Digest, a.ImageRef, a.Digest)
			}
		}},
		Scenario{Name: "survive-restart", Description: "after a restart the builder serves again and still builds", Run: func(t *T) {
			t.Restart()
			_, err := builderRun(t, builderRequest(t))
			t.Must(err, "Build after restart")
		}},
	)
}
