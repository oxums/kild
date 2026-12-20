//go:build !usercli

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// devFakes are the fake components kild dev starts on first run, one per kind.
// The container fake gets quick timings so the canvas comes alive fast.
var devFakes = []struct {
	id, name string
	config   json.RawMessage
}{
	{"c/fake", "Fake containers", nil},
	{"b/fake", "Fake builder", nil},
	{"bc/fake", "Fake build cache", nil},
	{"net/fake", "Fake network", nil},
	{"n/fake", "Fake ingress", nil},
	{"o/fake", "Fake telemetry", nil},
	{"g/fake", "Fake source", nil},
	{"v/fake", "Fake volumes", nil},
	{"s/fake", "Fake buckets", nil},
	{"f/fake", "Fake functions", nil},
	{"ai/fake", "Fake model", nil},
	{"dns/fake", "Fake DNS", nil},
	{"chat/fake", "Fake chat", nil},
	{"q/fake", "Fake queues", nil},
	{"kv/fake", "Fake key-value", nil},
}

func init() {
	var dataDir, listen, webURL, logLevel string
	var reset, noSeed bool
	cmd := &cobra.Command{
		Use:   "dev",
		Short: "Run Kild for development: fake components, a demo project, Vite-friendly",
		Long: `Runs the server with a development data directory (.kild-dev), every fake component
started in-process, and a seeded demo project (Redis with a volume and a web app) whose
deployments run on the fake pipeline. The setup link printed on first run points at the
Vite dev server, which proxies /v1 here (run both with: just dev).

  --reset   delete the dev data directory first (fresh database, new setup link)`,
		RunE: func(cmd *cobra.Command, args []string) error {
			abs, err := filepath.Abs(dataDir)
			if err != nil {
				return err
			}
			if reset {
				if base := filepath.Base(abs); !strings.Contains(base, "dev") {
					return fmt.Errorf("refusing to --reset %s: the directory name must contain \"dev\"", abs)
				}
				if err := os.RemoveAll(abs); err != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "  ✦ reset %s\n", abs)
			}
			web := strings.TrimSuffix(webURL, "/")
			log := newLogger(logLevel)
			if _, set := os.LookupEnv("KILD_TELEMETRY_FAKE_ENABLED"); !set {
				_ = os.Setenv("KILD_TELEMETRY_FAKE_ENABLED", "true") // dev's fake components report no real metrics
			}
			return runUntilSignal(serverConfig{
				DataDir: abs, Listen: listen, Logger: log,
				ExtraOrigins: devOrigins(web),
				SetupURL:     func(_, token string) string { return web + "/setup?token=" + token },
				OnReady: func(ctx context.Context, a *app) error {
					if err := startFakes(ctx, a); err != nil {
						log.Warn("starting fake components", "err", err)
					}
					if noSeed {
						return nil
					}
					seeded, err := a.srv.SeedDemo(ctx)
					if seeded {
						log.Info("seeded the demo project", "project", "example-project")
					}
					return err
				},
			})
		},
	}
	port := envOr("KILD_PORT", "7680")
	cmd.Flags().StringVar(&dataDir, "data", ".kild-dev", "dev data directory")
	cmd.Flags().StringVar(&listen, "listen", "127.0.0.1:"+port, "listen address (env KILD_PORT sets the port)")
	cmd.Flags().StringVar(&webURL, "web-url", envOr("KILD_WEB_URL", "http://localhost:5173"), "the Vite dev server, used in the setup link and trusted for cookies and the live socket")
	cmd.Flags().StringVar(&logLevel, "log-level", "info", "debug, info, warn or error")
	cmd.Flags().BoolVar(&reset, "reset", false, "delete the dev data directory before starting")
	cmd.Flags().BoolVar(&noSeed, "no-seed", false, "do not create the demo project")
	root.AddCommand(cmd)
}

// devOrigins trusts the Vite URL under both localhost spellings.
func devOrigins(web string) []string {
	out := []string{web}
	switch {
	case strings.Contains(web, "://localhost"):
		out = append(out, strings.Replace(web, "://localhost", "://127.0.0.1", 1))
	case strings.Contains(web, "://127.0.0.1"):
		out = append(out, strings.Replace(web, "://127.0.0.1", "://localhost", 1))
	}
	return out
}

// startFakes creates one instance of every fake component on first run and
// makes each the default of its kind.
func startFakes(ctx context.Context, a *app) error {
	existing, err := a.st.ListComponentInstances(ctx, "")
	if err != nil || len(existing) > 0 {
		return err
	}
	ctx = store.WithActor(ctx, "system")
	for _, f := range devFakes {
		snap, err := a.host.Create(ctx, component.CreateRequest{ID: newComponentID(), Component: f.id, Name: f.name, Config: f.config})
		if err != nil {
			a.log.Warn("fake component", "component", f.id, "err", err)
			continue
		}
		kind, _, _ := strings.Cut(f.id, "/")
		if err := a.st.SetDefaultComponentInstance(ctx, kind, snap.ID); err != nil {
			a.log.Warn("default component", "component", f.id, "err", err)
		}
	}
	return nil
}

func newComponentID() string { return domain.NewID(domain.PrefixComponent) }
