package conformance

import (
	"encoding/json"
	"slices"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/component/v1/componentv1connect"
)

func componentClient(t *T) componentv1connect.ComponentServiceClient {
	c := t.Conn()
	return componentv1connect.NewComponentServiceClient(c.HTTPClient, c.BaseURL)
}

func init() {
	Register("component",
		Scenario{Name: "info", Description: "GetInfo names the component, its kind, a version and both contracts", Run: func(t *T) {
			res, err := componentClient(t).GetInfo(t.Context(), connect.NewRequest(&componentv1.GetInfoRequest{}))
			t.Must(err, "GetInfo")
			in := res.Msg
			if in.Id == "" || in.Version == "" || in.DisplayName == "" {
				t.Errorf("id, version and display name are required; got %q, %q, %q", in.Id, in.Version, in.DisplayName)
			}
			names := []string{}
			for _, c := range in.Contracts {
				names = append(names, c.Name)
				if len(c.Versions) == 0 {
					t.Errorf("contract %s lists no versions", c.Name)
				}
			}
			for _, want := range []string{"component", in.Kind} {
				if !slices.Contains(names, want) {
					t.Errorf("contracts %v must include %q", names, want)
				}
			}
			if in.ConfigVersion == 0 {
				t.Errorf("config_version must start at 1")
			}
		}},
		Scenario{Name: "schema-renders", Description: "both config schemas pass the form linter", Run: func(t *T) {
			for _, is := range t.Info().SchemaIssues {
				t.Errorf("schema: %s", is)
			}
		}},
		Scenario{Name: "defaults-valid", Description: "the schema defaults form a valid config, so the empty form can be saved", Run: func(t *T) {
			res, err := componentClient(t).ValidateConfig(t.Context(), connect.NewRequest(&componentv1.ValidateConfigRequest{Config: t.Info().Defaults, ConfigVersion: t.Info().ConfigVersion}))
			t.Must(err, "ValidateConfig")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("default config rejected at %q: %s", e.Path, e.Message)
			}
		}},
		Scenario{Name: "rejects-invalid", Description: "ValidateConfig reports errors for a config that breaks the schema", Run: func(t *T) {
			res, err := componentClient(t).ValidateConfig(t.Context(), connect.NewRequest(&componentv1.ValidateConfigRequest{Config: []byte(`"not an object"`)}))
			t.Must(err, "ValidateConfig")
			if len(res.Msg.Diagnostics.GetErrors()) == 0 {
				t.Errorf("a string config was accepted")
			}
			if bad := wrongType(t.Info().InstanceSchema); bad != nil {
				res, err := componentClient(t).ValidateConfig(t.Context(), connect.NewRequest(&componentv1.ValidateConfigRequest{Config: bad}))
				t.Must(err, "ValidateConfig")
				if len(res.Msg.Diagnostics.GetErrors()) == 0 {
					t.Errorf("config %s was accepted", bad)
				}
			}
		}},
		Scenario{Name: "configure-atomic", Description: "a rejected Configure keeps the component serving its old config", Run: func(t *T) {
			_, err := componentClient(t).Configure(t.Context(), connect.NewRequest(&componentv1.ConfigureRequest{Config: []byte(`"not an object"`)}))
			if err == nil {
				t.Errorf("Configure accepted an invalid config")
			}
			res, err := grpchealth.NewClient(t.Conn().HTTPClient, t.Conn().BaseURL).Check(t.Context(), &grpchealth.CheckRequest{})
			t.Must(err, "health check")
			if res.Status != grpchealth.StatusServing {
				t.Errorf("health is %s after a rejected Configure, want SERVING", res.Status)
			}
		}},
		Scenario{Name: "health", Description: "the standard gRPC health service reports SERVING once configured", Run: func(t *T) {
			res, err := grpchealth.NewClient(t.Conn().HTTPClient, t.Conn().BaseURL).Check(t.Context(), &grpchealth.CheckRequest{})
			t.Must(err, "health check")
			if res.Status != grpchealth.StatusServing {
				t.Errorf("health is %s, want SERVING", res.Status)
			}
		}},
		Scenario{Name: "test-config", Description: "TestConfig answers for the running config without changing it", Run: func(t *T) {
			res, err := componentClient(t).TestConfig(t.Context(), connect.NewRequest(&componentv1.TestConfigRequest{Config: t.Config()}))
			t.Must(err, "TestConfig")
			if len(res.Msg.Steps) == 0 {
				t.Errorf("TestConfig returned no steps")
			}
		}},
		Scenario{Name: "migrate-identity", Description: "MigrateConfig from the current version returns the config unchanged", Run: func(t *T) {
			v := t.Info().ConfigVersion
			res, err := componentClient(t).MigrateConfig(t.Context(), connect.NewRequest(&componentv1.MigrateConfigRequest{Config: t.Config(), FromVersion: v}))
			t.Must(err, "MigrateConfig")
			if res.Msg.ConfigVersion != v || !jsonEqual(res.Msg.Config, t.Config()) {
				t.Errorf("identity migration changed the config to version %d: %s", res.Msg.ConfigVersion, res.Msg.Config)
			}
			_, err = componentClient(t).MigrateConfig(t.Context(), connect.NewRequest(&componentv1.MigrateConfigRequest{Config: t.Config(), FromVersion: v + 1}))
			if err == nil {
				t.Errorf("migrating from a newer version (%d) must fail", v+1)
			}
		}},
		Scenario{Name: "reconcile", Description: "Reconcile with no desired state succeeds and can be repeated", Run: func(t *T) {
			for i := 0; i < 2; i++ {
				_, err := componentClient(t).Reconcile(t.Context(), connect.NewRequest(&componentv1.ReconcileRequest{}))
				t.Must(err, "Reconcile")
			}
		}},
	)
}

// wrongType builds a config that sets the first scalar property to a value of the wrong type.
func wrongType(raw json.RawMessage) json.RawMessage {
	var doc struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	names := make([]string, 0, len(doc.Properties))
	for n := range doc.Properties {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		var v any
		switch doc.Properties[n].Type {
		case "string":
			v = 12345
		case "integer", "number", "boolean":
			v = "wrong"
		default:
			continue
		}
		b, _ := json.Marshal(map[string]any{n: v})
		return b
	}
	return nil
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return string(ja) == string(jb)
}
