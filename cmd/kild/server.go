//go:build !usercli

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/component/index"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/datalock"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/events"
	"github.com/lu2000luk/kild/core/helpers"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/netx"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/slowhost"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/plugins/ai/openai"
	"github.com/lu2000luk/kild/plugins/function/fwasm"
	"github.com/lu2000luk/kild/web"
)

var (
	setListen = config.NewString("server.http.listen", ":7680",
		config.Desc("Listen address", "Host and port the server listens on. KILD_PORT also sets the port (the web dev server uses it too)."),
		config.NeedsRestart())
	setPublicURL = config.NewString("server.public_url", "",
		config.Desc("Public URL", "The address people open, used in printed links (setup). Default: http://localhost:<port>."))
	setReadHeaderTimeout = config.NewDuration("server.http.read_header_timeout", 10*time.Second,
		config.Desc("Request header timeout", "How long a client may take to send request headers (slowloris protection)."),
		config.UnitOf("ms"), config.Range(100, 600_000), config.NeedsRestart(), config.IsAdvanced())
	setIdleTimeout = config.NewDuration("server.http.idle_timeout", 2*time.Minute,
		config.Desc("Keep-alive idle timeout", "How long an idle keep-alive connection stays open."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.NeedsRestart(), config.IsAdvanced())
	setShutdownTimeout = config.NewDuration("server.shutdown.timeout", 15*time.Second,
		config.Desc("Shutdown grace period", "How long a stopping server waits for requests, live clients and jobs to finish."),
		config.UnitOf("ms"), config.Range(0, 600_000))
	setLockWait = config.NewDuration("server.lock.wait", 10*time.Second,
		config.Desc("Wait for the data folder", "How long a starting server waits for another one to let go of the data folder, as in a restart, before it refuses to start."),
		config.UnitOf("ms"), config.Range(0, 600_000), config.NeedsRestart(), config.IsAdvanced())
	setLockBeat = config.NewDuration("server.lock.beat", 10*time.Second,
		config.Desc("Data folder sign of life", "How often the server writes into the data folder that it still runs. A server on another machine that shares the folder watches this for two and a half times as long before it takes over, because some shared disks do not pass on locks."),
		config.UnitOf("ms"), config.Range(1000, 300_000), config.NeedsRestart(), config.IsAdvanced())
	setWebDir = config.NewString("server.web.dir", "",
		config.Desc("Dashboard directory", "Serve the dashboard from this directory (e.g. web/dist) instead of the bundle built into the binary."),
		config.NeedsRestart(), config.IsAdvanced())
)

// serverConfig is how `kild server` and `kild dev` start the same stack.
type serverConfig struct {
	DataDir      string
	ConfigFile   string
	Listen       string   // flag override
	ExtraOrigins []string // trusted browser origins (dev: Vite)
	SetupURL     func(base, token string) string
	Logger       *slog.Logger
	OnReady      func(ctx context.Context, a *app) error // dev: seed
}

// app is the running server stack.
type app struct {
	st     store.Store
	cfg    *config.Resolver
	bus    *events.Bus
	runner *jobs.Runner
	host   *component.Host
	reg    *registry.Registry // nil when registry.enabled is false or it failed to start
	srv    *api.Server
	http   *http.Server
	ln     net.Listener
	log    *slog.Logger
	base   string
	lock   *datalock.Lock // on the data directory
}

// startApp opens the store and starts every part, in dependency order.
func startApp(ctx context.Context, sc serverConfig) (_ *app, err error) {
	log := sc.Logger
	if err := os.MkdirAll(sc.DataDir, 0o750); err != nil {
		return nil, err
	}
	cfgPath := sc.ConfigFile
	if cfgPath == "" {
		cfgPath = filepath.Join(sc.DataDir, "instance.yaml")
	}
	file, err := loadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	// Bootstrap settings come from instance.yaml/env only: overrides live in the database being opened.
	boot := config.NewResolver(nil, file)
	lock, err := lockData(ctx, sc.DataDir, cmp.Or(sc.Listen, setListen.Get(boot, config.Instance)), boot, log) // before the first write, which is a new master key
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			lock.Release()
		}
	}()
	master, source, generated, err := secrets.LoadMasterKey(sc.DataDir, nil)
	if err != nil {
		return nil, err
	}
	prev, err := secrets.LoadPreviousKeys(sc.DataDir)
	if err != nil {
		return nil, err
	}
	keys, err := secrets.New(master, prev...)
	if err != nil {
		return nil, err
	}
	log.Info("master key loaded", "source", source, "id", keys.PrimaryID())
	if generated {
		log.Warn("a new master key was generated: back it up; losing it loses every stored secret", "file", filepath.Join(sc.DataDir, secrets.KeyFile))
	}
	st, err := openConfiguredStore(ctx, sc.DataDir, boot, keys) // store.engine: SQLite in the data dir, or Postgres/MariaDB
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := keys.Verify(ctx, st); err != nil {
		_ = st.Close() // the error below is the one to report
		if generated {
			return nil, fmt.Errorf("%w: the master key file was just generated because none was found; restore the original %s or set %s", err, secrets.KeyFile, secrets.EnvMasterKey)
		}
		return nil, fmt.Errorf("%w: wrong master key? check %s, $CREDENTIALS_DIRECTORY/%s and %s", err, secrets.EnvMasterKey, secrets.CredentialName, secrets.KeyFile)
	}
	if err := finishKeyRotation(ctx, sc.DataDir, st, keys, log); err != nil {
		_ = st.Close() // the error below is the one to report
		return nil, err
	}
	if n, err := st.SealPlaintextSettings(ctx); err != nil {
		_ = st.Close() // the error below is the one to report
		return nil, fmt.Errorf("encrypt stored secret settings: %w", err)
	} else if n > 0 {
		log.Info("encrypted plaintext secret settings", "rows", n)
	}
	a := &app{st: st, log: log, lock: lock}
	ok := false
	defer func() {
		if !ok {
			a.close(context.Background())
		}
	}()
	a.cfg = config.NewResolver(st.ConfigStore(), file)
	for _, d := range config.Defs(false) {
		for _, r := range a.cfg.Refused(d) {
			log.Warn("a setting has a value it cannot have, so it is not used: correct it there and restart kild", "setting", d.Key, "where", r.Where, "err", r.Err)
		}
	}
	// Components fetch helper binaries (Caddy, BuildKit…) on demand into <data>/helpers, with stored overrides.
	helpers.SetDefault(helpers.New(helpers.Options{Config: a.cfg, DataDir: sc.DataDir}))
	slowhost.Use(a.cfg)
	slowhost.MeasureOnce(a.cfg, runtime.GOARCH, log)
	if a.bus, err = events.New(ctx, st, a.cfg); err != nil {
		return nil, err
	}
	go a.bus.Run(ctx)
	a.runner = jobs.New(st, a.cfg)
	a.host = component.New(component.Options{Store: api.ComponentStore{St: st}, Config: a.cfg, Logger: log,
		StateDir: filepath.Join(sc.DataDir, "components"), Pins: index.Pins(api.IndexRecords{Store: st}), Wasm: fwasm.Runner()})
	a.host.RegisterBuiltins()
	a.host.LoadPackages(ctx) // drop-in .kpkg packages (D99): before Start, so their stored instances find them

	bundle := web.Bundle()
	if dir := setWebDir.Get(a.cfg, config.Instance); dir != "" {
		bundle = os.DirFS(dir)
	}
	a.srv, err = api.New(api.Options{Store: st, Config: a.cfg, Bus: a.bus, Jobs: a.runner, Host: a.host, Agent: serverAgent(a.cfg, log),
		Version: versionString(), Logger: log, Web: bundle, ExtraOrigins: sc.ExtraOrigins, Keys: keys, DataDir: sc.DataDir})
	if err != nil {
		return nil, err
	}
	a.runner.Start(ctx)
	// ai/openai-compat was removed (D110): its instances become ai/openai with Chat Completions, before the host loads them.
	if n, err := (api.ComponentStore{St: st}).Replace(ctx, openai.CompatID, openai.ID, openai.FromCompat); err != nil {
		return nil, fmt.Errorf("move ai/openai-compat instances to ai/openai: %w (nothing was changed; Kild did not start so the instances are not half-moved: restart to retry)", err)
	} else if n > 0 {
		log.Info("ai/openai-compat was removed: its instances are now ai/openai with API set to Chat Completions; base URL, key and models are kept", "instances", n)
	}
	if err := a.host.Start(ctx); err != nil {
		return nil, err
	}
	// The registry is not essential to boot: a failure is logged with its fix and the dashboard stays reachable.
	if registry.Enabled(a.cfg) {
		if a.reg, err = registry.Open(registry.Options{Dir: filepath.Join(sc.DataDir, "registry"), Logger: log, Config: a.cfg}); err != nil {
			log.Error("image registry disabled: builds cannot push images until this is fixed", "err", err)
		} else if err = a.reg.Start(ctx); err != nil {
			log.Error("image registry disabled: builds cannot push images until this is fixed", "err", err)
			a.reg = nil
		}
		if a.reg != nil {
			a.reg.SetProtect(a.srv.KeepsImages(deploy.ProtectedImages(st))) // retention never prunes an image a deployment still runs, or an undo needs (D379)
			a.srv.SetRegistry(a.reg)                                        // pull-through cache and image updates (core/api/ops_cache.go)
		}
	}
	describe := func(ctx context.Context, comp string) ([]string, error) {
		info, err := a.host.Describe(ctx, comp)
		if err != nil {
			return nil, err
		}
		return info.SecretPaths, nil
	}
	if n, err := (api.ComponentStore{St: st}).SealPlaintextSecrets(ctx, describe); err != nil {
		return nil, fmt.Errorf("encrypt stored component secrets: %w", err)
	} else if n > 0 {
		log.Info("encrypted plaintext component secrets", "instances", n)
	}
	a.srv.Start(ctx)
	a.srv.StartSSH(ctx) // SSH gateway (core/sshgw); a busy port is logged, never fatal

	listen := sc.Listen
	if listen == "" {
		listen = setListen.Get(a.cfg, config.Instance)
		if p := os.Getenv("KILD_PORT"); p != "" && setListen.Get(a.cfg, config.Instance) == ":7680" {
			listen = ":" + p
		}
	}
	if a.ln, err = netx.Listen("tcp", listen); err != nil {
		return nil, fmt.Errorf("listen on %s: %w (another kild running? set --listen or KILD_PORT)", listen, err)
	}
	a.lock.Listening(a.ln.Addr().String())
	_, port, _ := net.SplitHostPort(a.ln.Addr().String())
	a.base = strings.TrimSuffix(setPublicURL.Get(a.cfg, config.Instance), "/")
	if a.base == "" {
		a.base = "http://localhost:" + port
	}
	a.http = &http.Server{Handler: a.srv.Handler(), ReadHeaderTimeout: setReadHeaderTimeout.Get(a.cfg, config.Instance),
		IdleTimeout: setIdleTimeout.Get(a.cfg, config.Instance), ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
	go func() {
		if err := a.http.Serve(a.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server", "err", err)
		}
	}()
	if err := a.srv.ServeS3(ctx, a.base); err != nil { // the S3 gateway is not essential to boot: logged with its fix
		log.Error("S3 gateway disabled: buckets can't be reached over S3 until this is fixed", "err", err)
	}
	if sc.OnReady != nil {
		if err := sc.OnReady(ctx, a); err != nil {
			return nil, err
		}
	}
	token, err := a.srv.Auth.KeepSetupToken(ctx, readSetupToken(sc.DataDir))
	if err != nil {
		return nil, err
	}
	log.Info("kild is running", "url", a.base, "api", a.base+"/v1/docs", "data", sc.DataDir, "version", versionString())
	if token != "" {
		url := a.base + "/setup?token=" + token
		if sc.SetupURL != nil {
			url = sc.SetupURL(a.base, token)
		}
		fmt.Fprintf(os.Stderr, "\n  ✦ First run: open this link to create the owner account (it works once):\n\n      %s\n\n", url)
	}
	// The installer prints the setup link from this file (scripts/install.sh); gone once setup is done.
	if err := writeSetupLink(sc.DataDir, a.base, token); err != nil {
		log.Warn("could not write the setup link file", "err", err)
	}
	ok = true
	return a, nil
}

// finishKeyRotation completes a master key rotation interrupted by a crash
// and rewraps any data key not under the primary master key (a no-op normally;
// after a rotation done by the CLI while a server ran, it catches keys that
// server made with the old key).
func finishKeyRotation(ctx context.Context, dataDir string, st *sqlite.Store, keys *secrets.Keyring, log *slog.Logger) error {
	k, err := secrets.FinishRotation(ctx, dataDir, st)
	if err != nil {
		return fmt.Errorf("finish master key rotation: %w", err)
	}
	if k != nil {
		if _, err := keys.SetPrimary(k); err != nil {
			return err
		}
		log.Warn("finished an interrupted master key rotation", "id", keys.PrimaryID())
	}
	var n int
	if err := st.Tx(ctx, func(tx store.Tx) error {
		n, err = keys.Rewrap(ctx, tx)
		return err
	}); err != nil {
		return fmt.Errorf("rewrap data keys: %w", err)
	}
	if n > 0 {
		log.Info("rewrapped data keys under the current master key", "keys", n)
	}
	return nil
}

// close stops everything in reverse order within the shutdown grace period.
func (a *app) close(ctx context.Context) {
	grace := 15 * time.Second
	if a.cfg != nil {
		grace = setShutdownTimeout.Get(a.cfg, config.Instance)
	}
	ctx, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	if a.srv != nil {
		_ = a.srv.Shutdown(ctx) // live clients get Goodbye first
	}
	if a.http != nil {
		_ = a.http.Shutdown(ctx)
	}
	if a.runner != nil {
		_ = a.runner.Stop(ctx)
	}
	if a.reg != nil {
		_ = a.reg.Close(ctx)
	}
	if a.host != nil {
		_ = a.host.Close(ctx)
	}
	if a.bus != nil {
		a.bus.Close()
	}
	if a.st != nil {
		_ = a.st.Close()
	}
	a.lock.Release() // last: whoever waits for it opens the database next
}

// lockData makes this the only server on a data directory.
func lockData(ctx context.Context, dir, listen string, cfg *config.Resolver, log *slog.Logger) (*datalock.Lock, error) {
	l, err := datalock.Take(ctx, dir, datalock.Options{Listen: listen, Wait: setLockWait.Get(cfg, config.Instance), Beat: setLockBeat.Get(cfg, config.Instance), Logger: log})
	var held *datalock.HeldError
	if errors.As(err, &held) {
		return nil, heldProblem(held)
	}
	if err != nil && ctx.Err() == nil {
		return nil, &cliError{What: "The data folder can't be locked", Why: err.Error(), Fix: "Make " + dir + " writable for the user that runs Kild, on a disk that has space, then start it again.", Code: "data_folder_lock", err: err}
	}
	return l, err
}

func heldProblem(held *datalock.HeldError) *cliError {
	e := &cliError{What: "Another Kild server uses this data folder", Why: held.Error() + ". Two servers on one folder would overwrite each other's data.", Code: "data_folder_in_use",
		Fix: "Use the one that runs, or give this one a folder of its own with --data. If the other one is an installed service, stop that service on its machine. Otherwise, there:"}
	switch {
	case held.Owner.PID == 0:
		e.Fix = "Look for another kild server that uses " + held.Dir + ", here and on every machine that shares the folder, and stop it. Or give this one a folder of its own with --data."
	case held.Owner.PID == 1: // only in a container. On its machine that number is the system itself
		e.Fix = "Use the one that runs, or give this one a folder of its own with --data. The other one runs in a container that calls itself " + held.Owner.Host + ". To stop it, on its machine (with Podman: podman stop):"
		e.Cmd = "docker stop " + held.Owner.Host
	case held.Owner.OS == "windows":
		e.Cmd = fmt.Sprintf("taskkill /PID %d", held.Owner.PID)
	default:
		e.Cmd = fmt.Sprintf("kill %d", held.Owner.PID)
	}
	return e
}

// runUntilSignal starts the stack and stops it on Ctrl+C or SIGTERM.
func runUntilSignal(sc serverConfig) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a, err := startApp(ctx, sc)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		err = nil
	case o := <-a.lock.Lost(): // this one was silent for so long that another took over: the database is theirs now
		// Not a.close: a tidy stop writes to the database once more.
		return &cliError{What: "Another Kild server took over the data folder", Why: o.String() + " started on it while this one could not be heard.", Fix: "Run one server on this folder. If its disk is shared between machines, look at why this machine lost it.", Code: "data_folder_lost"}
	}
	stop()
	a.log.Info("shutting down")
	a.close(context.Background())
	return err
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level))
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
}

func init() {
	var dataDir, cfgFile, listen, logLevel string
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the Kild server (API, live hub, dashboard, components)",
		Long: `Runs the Kild control plane: the API at /v1 (docs at /v1/docs), the live socket at /v1/live,
the dashboard, the job runner and the component host.

On first start it prints a one-time setup link: whoever opens it first becomes the owner.
Settings come from defaults, <data>/instance.yaml, KILD_* environment variables and the
Settings screen, in that order.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUntilSignal(serverConfig{DataDir: dataDir, ConfigFile: cfgFile, Listen: listen, Logger: newLogger(logLevel)})
		},
	}
	cmd.Flags().StringVar(&dataDir, "data", envOr("KILD_DATA_DIR", defaultDataDir()), "data directory (database, component state); env KILD_DATA_DIR")
	cmd.Flags().StringVar(&cfgFile, "config", "", "instance.yaml path (default <data>/instance.yaml)")
	cmd.Flags().StringVar(&listen, "listen", "", "listen address, overrides server.http.listen (e.g. :7680)")
	cmd.Flags().StringVar(&logLevel, "log-level", "info", "debug, info, warn or error")
	root.AddCommand(cmd)

	var out string
	openapi := &cobra.Command{
		Use:   "openapi",
		Short: "Print the API's OpenAPI 3.1 document",
		Long:  "Prints the OpenAPI document the server serves at /v1/openapi.json, without starting anything. Used to generate the TypeScript client.",
		RunE: func(cmd *cobra.Command, args []string) error {
			doc, err := openAPIDoc(cmd.Context())
			if err != nil {
				return err
			}
			if out == "" {
				_, err = os.Stdout.Write(append(doc, '\n'))
				return err
			}
			if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil { // buf generate's clean removes gen/openapi
				return err
			}
			return os.WriteFile(out, append(doc, '\n'), 0o644)
		},
	}
	openapi.Flags().StringVarP(&out, "out", "o", "", "write to this file instead of stdout")
	root.AddCommand(openapi)
}

// openAPIDoc builds the API against a throwaway in-memory database to print its spec.
func openAPIDoc(ctx context.Context) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dir, err := os.MkdirTemp("", "kild-openapi-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }() // best-effort temp cleanup
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db")})
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	bus, err := events.New(ctx, st, nil)
	if err != nil {
		return nil, err
	}
	defer bus.Close()
	srv, err := api.New(api.Options{Store: st, Bus: bus, Version: versionString(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		return nil, err
	}
	return srv.OpenAPI()
}

// serverAgent connects the deploy engine to the kild agent per deploy.agent
// (nil: components run in the server). A token that cannot be read is logged
// with its fix; the server still starts so the dashboard stays reachable.
func serverAgent(cfg *config.Resolver, log *slog.Logger) deploy.AgentConn {
	mode := deploy.SetAgent.Get(cfg, config.Instance)
	tok := agent.TokenPath(cfg)
	if mode == "off" {
		return nil
	}
	if mode == "auto" {
		if _, err := os.Stat(tok); runtime.GOOS != "linux" || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	cl, err := agent.Dial(agent.SetSocket.Get(cfg, config.Instance), tok)
	if err != nil {
		log.Error("deployments cannot reach the container backend, volumes or network until this is fixed (or set deploy.agent=off)", "err", err)
		return nil
	}
	return cl
}
