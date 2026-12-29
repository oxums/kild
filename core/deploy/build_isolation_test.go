package deploy_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// TestBuildIsolation: the code of a fork never builds beside everything else
// when it has to have a microVM, and the team's own is not held up by that.
func TestBuildIsolation(t *testing.T) {
	w := newWorld(t)
	fork, broken := false, error(nil)
	w.runner = jobs.New(w.st, w.cfg)
	w.eng = deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Jobs: w.runner, Components: w.spy, Version: "test", Logger: slog.New(slog.DiscardHandler),
		Untrusted: func(context.Context, store.Ops, string) (bool, error) { return fork, broken }})
	w.runner.Start(w.ctx)
	w.eng.Start(w.ctx)
	w.set("builder.isolation.untrusted", "microvm")
	must(t, w.st.CreateComponentInstance(w.ctx, &domain.ComponentInstance{ID: w.inst["b"], Kind: "b", Component: "b/fake", Name: "b", Enabled: true})) // what BuildFiles looks through

	d := w.waitState(w.deploy("ours").ID, domain.DeployActive, 10*time.Second)
	if d.State != domain.DeployActive || w.spy.lastBuild(t).Isolation != nil {
		t.Fatal("the team's own code counts as a fork's")
	}
	count := func() int {
		w.spy.mu.Lock()
		defer w.spy.mu.Unlock()
		return len(w.spy.builds)
	}
	builds := count()

	// The project may not undo what the whole server asks for.
	if err := w.cfg.Set(config.Ref{Scope: config.ScopeProject, ID: w.proj.ID}, "builder.isolation.untrusted", "container", "test"); err != nil {
		t.Fatal(err)
	}
	fork = true
	d = w.waitState(w.deploy("theirs").ID, domain.DeployFailed, 10*time.Second)
	for _, want := range []string{"builder.isolation.untrusted asks for a microVM", "b/fake cannot build in one", "kild config set builder.isolation.untrusted container", "comes from a fork"} {
		if !strings.Contains(d.Message, want) {
			t.Errorf("%q does not say %q", d.Message, want)
		}
	}

	broken = errors.New("the database is busy")
	if d = w.waitState(w.deploy("unknown").ID, domain.DeployFailed, 10*time.Second); !strings.Contains(d.Message, "the database is busy") {
		t.Errorf("it is not known whose code it is: %q", d.Message)
	}
	fork, broken = false, nil

	// A value of a newer Kild may ask for a microVM: it does not mean a container.
	prj := config.Ref{Scope: config.ScopeProject, ID: w.proj.ID}
	must(t, w.st.SetOverride(w.ctx, config.Override{Ref: prj, Key: "builder.isolation", Value: []byte(`"gvisor"`)}))
	if d = w.waitState(w.deploy("newer").ID, domain.DeployFailed, 10*time.Second); !strings.Contains(d.Message, `builder.isolation is "gvisor" for the project `+w.proj.ID) {
		t.Errorf("a value nobody knows: %q", d.Message)
	}
	must(t, w.st.DeleteOverride(w.ctx, prj, "builder.isolation"))

	// What is no deployment's asks too: a function, but not Kild's own toolchains.
	w.set("builder.isolation", "microvm")
	files := func(project string) error {
		_, err := w.eng.BuildFiles(w.ctx, deploy.FilesBuild{ID: "wtc_1", Dockerfile: "FROM scratch", Repo: "kild/x", Tag: "y", Project: project, Environment: w.env.ID}, func(*builderv1.BuildResponse) {})
		return err
	}
	if err := files(w.proj.ID); err == nil || !strings.Contains(err.Error(), "builder.isolation asks for a microVM") {
		t.Errorf("a function: %v", err)
	}
	if n := count(); n != builds {
		t.Errorf("%d builds ran beside the others, want none", n-builds)
	}
	if err := files(""); err != nil {
		t.Errorf("a toolchain: %v", err)
	}
}

type oneLogin struct{}

func (oneLogin) ForImage(context.Context, string, string, string) *containerv1.ImageAuth { return nil }
func (oneLogin) ForBuild(context.Context, string) ([]*builderv1.RegistryLogin, []string) {
	return []*builderv1.RegistryLogin{{Server: "ghcr.io", Password: "x"}}, nil
}

// TestUnknownForkGetsNoLogin: a try that cannot tell whose code it is builds
// without the logins the try before had, and says so.
func TestUnknownForkGetsNoLogin(t *testing.T) {
	w := newWorld(t)
	var broken error
	eng := deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Jobs: jobs.New(w.st, w.cfg), Components: w.spy, Version: "test", Logger: slog.New(slog.DiscardHandler), Logins: oneLogin{},
		Untrusted: func(context.Context, store.Ops, string) (bool, error) { return false, broken }})
	req, log := &builderv1.BuildRequest{}, ""
	try := func() (n int) {
		in := build.IsolatedBuild{Project: w.proj.ID, Environment: w.env.ID, Log: func(l string) { log += l }}
		must(t, eng.Isolate(w.ctx, in, w.inst["b"], nil, req, func(builderv1connect.BuilderServiceClient) error { n = len(req.RegistryLogins); return nil }))
		return n
	}
	if n := try(); n != 1 || log != "" {
		t.Fatalf("the team's own code: %d logins, log %q", n, log)
	}
	broken = errors.New("the database is busy")
	if n := try(); n != 0 || !strings.Contains(log, "the database is busy") || !strings.Contains(log, "gets no registry logins") {
		t.Fatalf("it is not known whose code it is: %d logins, log %q", n, log)
	}
}
