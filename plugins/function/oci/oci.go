// Package oci is f/oci: a process-tier function from an image (docs/10). The
// image serves HTTP on $PORT; schedule and queue triggers arrive as a POST
// in CloudEvents binary mode with x-kild-trigger and x-kild-trigger-token
// (the same contract as Knative's and OpenFaaS's HTTP functions). The core
// runs it on the chosen container backend, scaled to zero when idle.
package oci

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/distribution/reference"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
	"github.com/lu2000luk/kild/plugins/function/internal/process"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "f/oci"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	DefaultPort int  `json:"defaultPort"`
	RequirePin  bool `json:"requireDigest"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Image functions",
  "properties": {
    "defaultPort": {"type": "integer", "default": 8080, "minimum": 1, "maximum": 65535, "title": "Default port",
      "description": "The port a function's image listens on when the function sets none ($PORT is set to it).", "x-ui": {"group": "Runtime", "order": 1}},
    "requireDigest": {"type": "boolean", "default": false, "title": "Require a digest",
      "description": "Refuse images not pinned by digest (name@sha256:…), so a deploy always runs the same bytes.", "x-ui": {"group": "Runtime", "order": 2}}
  }
}`)

type planner struct{ cfg *sdk.Config[Config] }

func (p planner) Capabilities() *functionv1.Capabilities {
	return &functionv1.Capabilities{Runtimes: []string{"any OCI image"}, Concurrency: "instance: the image's own server",
		Isolation: "container (the bound container backend)", Languages: []string{"any"}}
}

func (p planner) port(m *functionv1.Manifest) uint32 {
	if m.Port > 0 {
		return m.Port
	}
	if d := p.cfg.Get().DefaultPort; d > 0 {
		return uint32(d) //nolint:gosec // schema range
	}
	return 8080
}

func (p planner) Check(m *functionv1.Manifest) *manifest.Diag {
	d := manifest.Common(m, false, 0)
	if m == nil {
		return d
	}
	switch named, err := reference.ParseNormalizedNamed(strings.TrimSpace(m.Image)); {
	case m.Image == "":
		d.Error("/image", "required", "f/oci runs an image: set one, e.g. ghcr.io/acme/hello:1.2 (it must serve HTTP on $PORT)")
	case err != nil:
		d.Error("/image", "invalid", "%q is not an image reference (%v): write it as registry/name:tag or name@sha256:…", m.Image, err)
	case p.cfg.Get().RequirePin:
		if _, ok := named.(reference.Digested); !ok {
			d.Error("/image", "unpinned", "this runner requires images pinned by digest: append @sha256:… to %s", m.Image)
		}
	}
	if len(m.Files) > 0 {
		d.Warn("/files", "ignored", "f/oci runs the image as it is: the function's files are not used (use f/source to build from files)")
	}
	if len(m.GetPermissions().GetRead()) > 0 || len(m.GetPermissions().GetWrite()) > 0 || len(m.GetPermissions().GetEnv()) > 0 {
		d.Warn("/permissions", "ignored", "permission flags apply to f/deno; a container is limited by the container backend instead")
	}
	return d
}

func (p planner) Plan(m *functionv1.Manifest) (*functionv1.ProcessPlan, error) {
	port := p.port(m)
	return &functionv1.ProcessPlan{Image: strings.TrimSpace(m.Image), Port: port, Env: map[string]string{"KILD_FUNCTION_ID": m.FunctionId}}, nil
}

// New is the Factory.
func New(*sdk.Env) (*sdk.Plugin, error) {
	cfg := &sdk.Config[Config]{}
	svc := &process.Service{P: planner{cfg}, ID: ID}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "function", Version: "0.1.0", DisplayName: "Image functions", Icon: "box",
			Description:    "Runs a function from an OCI image that serves HTTP, on the chosen container backend, scaled to zero when idle.",
			Contracts:      map[string][]string{"function": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error { _, err := cfg.Set(raw); return err },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(functionv1connect.NewFunctionServiceHandler(svc, opts...))
		},
	}, nil
}
