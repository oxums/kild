package sdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The process-mode handshake, modelled on hashicorp/go-plugin:
//
//  1. The host spawns the binary with the env vars below. A binary started
//     without the magic cookie prints a hint and exits, so running it by hand is harmless.
//  2. The component listens on a unix socket (Windows 10+ has AF_UNIX) or, if
//     that fails or the host asks for it, on loopback TCP.
//  3. It prints one line on stdout:  kild|<protocol>|<network>|<address>
//  4. Every request carries "Authorization: Bearer $KILD_COMPONENT_TOKEN".
//  5. Closing stdin (or SIGTERM) asks for a graceful shutdown; the host kills after its stop timeout.
//
// sdk/BEHAVIOUR.md is the whole contract, for every SDK.
const (
	EnvMagic     = "KILD_COMPONENT_MAGIC"
	MagicValue   = "6f1d3c2e-kild-component-v1" // never change: old binaries check it
	EnvProtocol  = "KILD_COMPONENT_PROTOCOL"    // comma list of core protocol versions the host speaks
	EnvSocket    = "KILD_COMPONENT_SOCKET"      // unix socket path the host suggests
	EnvTransport = "KILD_COMPONENT_TRANSPORT"   // auto | unix | tcp
	EnvToken     = "KILD_COMPONENT_TOKEN"
	EnvInstance  = "KILD_COMPONENT_INSTANCE"
	EnvStateDir  = "KILD_COMPONENT_STATE_DIR"
	EnvLogLevel  = "KILD_COMPONENT_LOG_LEVEL" // debug | info | warn | error

	// ProtocolVersion is the handshake/core protocol, not a contract version.
	ProtocolVersion = 1
	// ExitCrash is the exit code of Env.Crash in process mode.
	ExitCrash = 3
	// DefaultGrace is how long a stop waits for running calls. Shorter than the host's component.stop.timeout (5s), after which it kills.
	DefaultGrace = 3 * time.Second
	// closeTime is what Plugin.Close gets on top of the grace time before the process exits anyway.
	closeTime = time.Second
)

// Handshake is the parsed stdout line.
type Handshake struct {
	Protocol int
	Network  string // "unix" | "tcp"
	Address  string
}

func (h Handshake) String() string {
	return fmt.Sprintf("kild|%d|%s|%s", h.Protocol, h.Network, h.Address)
}

// ParseHandshake parses "kild|1|unix|/path". The address may contain '|' on no
// platform we support, but SplitN keeps it intact anyway.
func ParseHandshake(line string) (Handshake, error) {
	parts := strings.SplitN(strings.TrimSpace(line), "|", 4)
	if len(parts) != 4 || parts[0] != "kild" {
		return Handshake{}, fmt.Errorf("not a kild handshake: %q", truncate(line, 120))
	}
	v, err := strconv.Atoi(parts[1])
	if err != nil {
		return Handshake{}, fmt.Errorf("bad protocol version %q", parts[1])
	}
	if parts[2] != "unix" && parts[2] != "tcp" {
		return Handshake{}, fmt.Errorf("unknown network %q", parts[2])
	}
	return Handshake{Protocol: v, Network: parts[2], Address: parts[3]}, nil
}

// NewLogger returns the structured logger components use: JSON lines on w,
// which the host parses into the component's log view.
func NewLogger(w io.Writer, level string) *slog.Logger {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level))
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l}))
}

// Main runs f in process mode and never returns.
func Main(f Factory) {
	os.Exit(run(f))
}

func run(f Factory) int {
	if os.Getenv(EnvMagic) != MagicValue {
		fmt.Fprintln(os.Stderr, "This is a Kild component. It is started by kild, not by hand.\n"+
			"To test it, run:  kild conformance --kind <kind> "+os.Args[0])
		return 1
	}
	if !speaks(os.Getenv(EnvProtocol), ProtocolVersion) {
		fmt.Fprintf(os.Stderr, "kild host speaks protocol %q; this component speaks %d. Update one of them.\n", os.Getenv(EnvProtocol), ProtocolVersion)
		return 1
	}
	// When the host dies, stderr is a broken pipe: without this the next log line would kill the process before Close ran.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	log := NewLogger(os.Stderr, os.Getenv(EnvLogLevel))
	env := &Env{InstanceID: os.Getenv(EnvInstance), StateDir: os.Getenv(EnvStateDir), Logger: log}
	token := os.Getenv(EnvToken)
	if token == "" { // loopback TCP is open to every user of the machine: never serve without one
		log.Error("start failed", "err", EnvToken+" is empty: the host gives every component a token, and this one does not serve without it. Start it through kild, or test it with `kild conformance`")
		return 1
	}
	srv, err := NewServer(f, env, token)
	if err != nil {
		log.Error("start failed", "err", err)
		return 1
	}
	ln, hs, err := listen(os.Getenv(EnvTransport), os.Getenv(EnvSocket), log)
	if err != nil {
		log.Error("listen failed", "err", err)
		return 1
	}
	if hs.Network == "unix" {
		defer func() { _ = os.Remove(hs.Address) }() // best-effort socket cleanup
	}
	if _, err := fmt.Fprintln(os.Stdout, hs.String()); err != nil { // the host reads the handshake from stdout
		log.Error("handshake failed", "err", err)
		return 1
	}

	signaled, release := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer release()
	ctx, stop := context.WithCancel(signaled) // of its own: release would let the next SIGTERM kill us in the grace time
	defer stop()
	go func() { // stdin EOF = the host asks us to stop
		_, _ = io.Copy(io.Discard, os.Stdin)
		stop()
	}()
	go func() {
		<-ctx.Done()
		grace := srv.plugin.Grace
		if grace <= 0 {
			grace = DefaultGrace
		}
		time.AfterFunc(grace+closeTime, func() { // a Close that hangs does not hold the stop up
			log.Warn("close did not finish in time; exiting")
			if hs.Network == "unix" {
				_ = os.Remove(hs.Address)
			}
			os.Exit(0)
		})
		shut, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	err = srv.Serve(ln)
	var crash *CrashError
	switch {
	case errors.As(err, &crash):
		return ExitCrash
	case err != nil:
		log.Error("serve failed", "err", err)
		return 1
	}
	return 0
}

func listen(transport, socket string, log *slog.Logger) (net.Listener, Handshake, error) {
	if transport != "tcp" {
		if socket == "" {
			socket = filepath.Join(os.TempDir(), fmt.Sprintf("kild-c-%d.sock", os.Getpid()))
		}
		_ = os.Remove(socket) // a stale socket from a crashed run
		ln, err := net.Listen("unix", socket)
		if err == nil {
			return ln, Handshake{ProtocolVersion, "unix", socket}, nil
		}
		if len(socket) > maxSocketPath {
			err = fmt.Errorf("%w (the path is %d bytes long; Linux allows 107, macOS 103)", err, len(socket))
		}
		if transport == "unix" {
			return nil, Handshake{}, fmt.Errorf("cannot listen on the unix socket %s: %w. Set component.socket.dir to a short folder this user can write to, or component.transport to auto or tcp", socket, err)
		}
		log.Warn("no unix socket; using loopback TCP", "socket", socket, "err", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, Handshake{}, err
	}
	return ln, Handshake{ProtocolVersion, "tcp", ln.Addr().String()}, nil
}

// maxSocketPath is the shorter of the two systems' limits.
const maxSocketPath = 103

func speaks(list string, v int) bool {
	if list == "" {
		return true // an older host that does not say; try
	}
	for _, s := range strings.Split(list, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n == v {
			return true
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
