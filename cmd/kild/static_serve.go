//go:build !usercli

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/core/static"
	"github.com/spf13/cobra"
)

// kild static-serve is the process that serves static sites (D208, D256). The
// core starts it detached and adopts it after a restart, so sites stay up
// while the core restarts or updates.
func init() {
	var rootDir, addr, logLevel string
	var manifests int
	cmd := &cobra.Command{
		Use:    "static-serve",
		Short:  "Serve static sites from the content-addressed store (started by the core)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			abs, err := filepath.Abs(rootDir)
			if err != nil {
				return err
			}
			st := &static.Store{Root: abs}
			log := newLogger(logLevel)
			token, err := st.ReadToken()
			if err != nil {
				return err
			}
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			sv := static.NewServer(st, manifests, log)
			sv.Health = static.Health{Service: "kild-static-serve", Version: versionString(), Root: abs, Addr: addr, Manifests: manifests, PID: os.Getpid()}
			sv.Token, sv.Stop = token, stop
			hs := &http.Server{Handler: sv, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
			errc := make(chan error, 1)
			go func() { errc <- hs.Serve(ln) }()
			log.Info("static-serve listening", "addr", ln.Addr().String(), "root", abs)
			select {
			case err := <-errc:
				return err
			case <-ctx.Done():
			}
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := hs.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&rootDir, "root", "", "the store's directory (<data>/static)")
	f.StringVar(&addr, "addr", "127.0.0.1:7391", "listen address (setting static.serve.addr)")
	f.IntVar(&manifests, "manifests", 256, "manifests kept in memory (setting static.manifests.cache)")
	f.StringVar(&logLevel, "log-level", "info", "debug, info, warn or error")
	_ = cmd.MarkFlagRequired("root")
	root.AddCommand(cmd)
}
