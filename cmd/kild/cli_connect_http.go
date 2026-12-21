package main

// kild connect --mode http (D312): ports mode's SSH connection carried in a
// WebSocket on the dashboard's own HTTPS address, so it gets out wherever
// the web does (port 443, HTTPS_PROXY), plus a local proxy that reaches
// every .internal name without root: HTTP CONNECT, plain HTTP proxying and
// SOCKS5 (RFC 1928) on one port, told apart by the first byte, and a PAC
// file at /proxy.pac for browsers and system proxy settings.

import (
	"bufio"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
)

// wsDialer opens the session's stream with the CLI's HTTP client (its TLS
// trust, and HTTPS_PROXY from the environment) and signs in to the gateway
// over it.
// shortcut: proxies come from HTTPS_PROXY/ALL_PROXY only; a Windows or macOS system proxy or PAC is not read. Read them when people ask.
func wsDialer(c *apiClient) func(ctx context.Context, s *connectSession) (tunnelClient, error) {
	return func(ctx context.Context, s *connectSession) (tunnelClient, error) {
		hdr := http.Header{"Authorization": {"Bearer " + s.Token}, "User-Agent": {userAgent()}}
		dctx, cancel := context.WithTimeout(ctx, c.timeout)
		ws, res, err := websocket.Dial(dctx, c.url(s.Stream, nil), &websocket.DialOptions{HTTPClient: c.hc, HTTPHeader: hdr, CompressionMode: websocket.CompressionDisabled})
		cancel()
		if err != nil {
			return nil, wsRefusal(c, res, err)
		}
		nc := websocket.NetConn(ctx, ws, websocket.MessageBinary)
		return sshOver(ctx, nc, c.base.Host, s, time.Duration(max(s.KeepaliveSeconds, 5))*time.Second)
	}
}

// wsRefusal explains a WebSocket that did not open. Kild's own problems
// keep their code (peer_revoked, mode_off: keep stops on those); 401 renews
// the session; a 5xx is a restart in progress (tried again); anything else
// is a proxy or router that does not pass WebSockets.
func wsRefusal(c *apiClient, res *http.Response, err error) error {
	if res == nil {
		if strings.Contains(err.Error(), "proxyconnect") {
			return &cliError{What: "Your HTTP proxy refused the connection", Why: err.Error(),
				Fix: "Check HTTPS_PROXY (it is used as set in this shell), or unset it to connect directly.", Code: "proxy_refused", err: err}
		}
		return err
	}
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return &cliError{What: "Kild refused the session's token", Why: "It expired or was revoked.", Code: "auth_refused"}
	case res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("%s answered %s (restarting?)", c.base.Host, res.Status)
	}
	if strings.Contains(res.Header.Get("Content-Type"), "problem+json") {
		return c.problemErr(res)
	}
	via := ""
	if p := os.Getenv("HTTPS_PROXY") + os.Getenv("https_proxy"); p != "" {
		via = " (HTTPS_PROXY is set)"
	}
	return &cliError{What: "The WebSocket to " + c.base.Host + " was refused",
		Why: fmt.Sprintf("Something between this computer and Kild%s answered %s instead of switching to a WebSocket: a corporate proxy that blocks WebSockets, "+
			"or a router in front of Kild that does not pass the Upgrade and Connection headers.", via, res.Status),
		Fix: "Ask for WebSockets to " + c.base.Host + " to be allowed (the dashboard's live updates need them too), or pass Upgrade through the router " +
			"(nginx: proxy_http_version 1.1 and proxy_set_header Upgrade $http_upgrade, Connection \"upgrade\"). Ports mode uses the SSH port instead:",
		Cmd: "kild connect --mode ports", Code: "upgrade_refused"}
}

// listenProxy opens the local proxy's port. One asked for with --proxy-port
// that is taken is an error naming a free one; the setting's default moves
// to the next free port.
func listenProxy(bind string, port int, explicit bool, listen func(string) (net.Listener, error)) (net.Listener, error) {
	ln, err := listen(net.JoinHostPort(bind, strconv.Itoa(port)))
	if err == nil {
		return ln, nil
	}
	for p := port + 1; p < port+200 && p < 65536; p++ {
		ln2, err2 := listen(net.JoinHostPort(bind, strconv.Itoa(p)))
		if err2 != nil {
			continue
		}
		if !explicit {
			return ln2, nil
		}
		_ = ln2.Close()
		return nil, &cliError{What: fmt.Sprintf("Local port %d is taken", port), Why: "Another program on this computer listens on it (" + err.Error() + ").",
			Fix: fmt.Sprintf("Port %d is free. Pick it, or leave --proxy-port out and kild picks one:", p), Cmd: fmt.Sprintf("--proxy-port %d", p), Code: "port_in_use"}
	}
	return nil, &cliError{What: "No free port for the local proxy", Why: fmt.Sprintf("Ports %d to %d on %s are all taken.", port, port+199, bind),
		Fix: "Pick one yourself, or run without the proxy (local ports only):", Cmd: "--proxy-port 0", Code: "port_in_use"}
}

// proxyEnv is what points programs at the local proxy. Both spellings:
// curl reads only lowercase http_proxy; socks5h resolves names at the proxy,
// which .internal names need.
func proxyEnv(addr string) [][2]string {
	h, s := "http://"+addr, "socks5h://"+addr
	no := "localhost,127.0.0.1,::1"
	return [][2]string{{"HTTP_PROXY", h}, {"http_proxy", h}, {"HTTPS_PROXY", h}, {"https_proxy", h}, {"ALL_PROXY", s}, {"all_proxy", s}, {"NO_PROXY", no}, {"no_proxy", no}}
}

// envLines writes proxyEnv for a shell: sh (also bash, zsh), fish, powershell or cmd.
func envLines(addr, shell string) (string, error) {
	var b strings.Builder
	for _, kv := range proxyEnv(addr) {
		switch shell {
		case "sh", "bash", "zsh":
			fmt.Fprintf(&b, "export %s=%q\n", kv[0], kv[1])
		case "fish":
			fmt.Fprintf(&b, "set -gx %s %q\n", kv[0], kv[1])
		case "powershell", "pwsh":
			if kv[0] == strings.ToLower(kv[0]) {
				continue // the environment is case-insensitive on Windows
			}
			fmt.Fprintf(&b, "$env:%s = '%s'\n", kv[0], kv[1])
		case "cmd":
			if kv[0] == strings.ToLower(kv[0]) {
				continue
			}
			fmt.Fprintf(&b, "set %s=%s\n", kv[0], kv[1])
		default:
			return "", &cliError{What: "Unknown shell " + strconv.Quote(shell), Fix: "Use sh, fish, powershell or cmd:", Cmd: "kild connect env --shell sh", Code: "usage"}
		}
	}
	return b.String(), nil
}

func defaultShell() string {
	if runtime.GOOS == "windows" {
		return "powershell"
	}
	if strings.HasSuffix(os.Getenv("SHELL"), "fish") {
		return "fish"
	}
	return "sh"
}

func printProxy(addr string) {
	stdout.printf("%s %s %s  %s\n", stdout.label(""), stdout.glyph(gOK), "proxy", stdout.paint(rBold, addr)+stdout.paint(rDim, "  HTTP and SOCKS5 for every .internal name"))
	stdout.note("", "In another shell: eval \"$(kild connect env)\" (PowerShell: kild connect env | Invoke-Expression). Browsers: proxy auto-config http://"+addr+"/proxy.pac")
}

// pacFile sends .internal names to the proxy and everything else direct.
func pacFile(addr string) string {
	return "function FindProxyForURL(url, host) {\n" +
		"  if (dnsDomainIs(host, \".internal\")) return \"PROXY " + addr + "; SOCKS5 " + addr + "\";\n" +
		"  return \"DIRECT\";\n}\n"
}

// insideHost says which destinations the proxy sends into the environment:
// .internal names and the bare names of its services. Everything else
// (addresses included: a laptop's own network is private too) is dialled
// directly, so a shell with the proxy exported still reaches the internet.
func insideHost(fw []connectForward) func(host string) bool {
	var bare []string
	for _, f := range fw {
		bare = append(bare, strings.ToLower(strings.TrimSuffix(f.Host, ".internal")))
	}
	return func(host string) bool {
		h := strings.ToLower(strings.TrimSuffix(host, "."))
		return strings.HasSuffix(h, ".internal") || slices.Contains(bare, h)
	}
}

// localProxy serves HTTP CONNECT, plain HTTP proxying and SOCKS5 on one port.
type localProxy struct {
	run    *portsRun
	inside func(host string) bool
	direct func(ctx context.Context, network, addr string) (net.Conn, error) // nil: a plain dialer
}

func (p *localProxy) serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go p.handle(c)
	}
}

// dial reaches host:port: through the environment, or directly. The error
// is the gateway's own reason (service not running, destination refused).
func (p *localProxy) dial(host string, port int) (net.Conn, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if !p.inside(host) {
		if p.direct != nil {
			return p.direct(p.run.ctx, "tcp", addr)
		}
		d := net.Dialer{Timeout: p.wait()}
		return d.DialContext(p.run.ctx, "tcp", addr)
	}
	cl, _, err := p.run.client(time.Duration(max(p.run.sess.MaxBackoffSecs, 1)) * time.Second)
	if err != nil {
		return nil, fmt.Errorf("kild connect is reconnecting: %w", err)
	}
	rc, err := cl.Dial("tcp", addr)
	if err != nil {
		return nil, errors.New(gatewayReason(err))
	}
	return rc, nil
}

// wait is connect.handshake.timeout: how long a program may take to say
// where it connects, and an outside address to answer.
func (p *localProxy) wait() time.Duration {
	return time.Duration(max(p.run.sess.HandshakeSeconds, 1)) * time.Second
}

func (p *localProxy) handle(c net.Conn) {
	br := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(p.wait())) // a client that never says what it wants
	first, err := br.Peek(1)
	if err != nil {
		_ = c.Close()
		return
	}
	if first[0] == 5 {
		p.socks(c, br)
		return
	}
	p.http(c, br)
}

// bufConn reads what the bufio.Reader holds before the connection itself.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b bufConn) CloseWrite() error {
	if cw, ok := b.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (p *localProxy) http(c net.Conn, br *bufio.Reader) {
	req, err := http.ReadRequest(br)
	if err != nil {
		_ = c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	reply := func(code int, text string) {
		_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", code, http.StatusText(code), len(text)+1, text+"\n")
		_ = c.Close()
	}
	if req.Method != http.MethodConnect && req.URL.Host == "" { // asked of the proxy itself
		if req.URL.Path == "/proxy.pac" {
			body := pacFile(c.LocalAddr().String())
			_, _ = fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: application/x-ns-proxy-autoconfig\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
			_ = c.Close()
			return
		}
		reply(http.StatusNotFound, "This is kild connect's local proxy. Use it as an HTTP or SOCKS5 proxy, or its auto-config at /proxy.pac.")
		return
	}
	host, port := req.URL.Hostname(), req.URL.Port()
	if port == "" {
		port = map[bool]string{true: "443", false: "80"}[req.Method == http.MethodConnect || req.URL.Scheme == "https"]
	}
	n, _ := strconv.Atoi(port)
	rc, err := p.dial(host, n)
	if err != nil {
		reply(http.StatusBadGateway, "kild connect: "+net.JoinHostPort(host, port)+": "+err.Error())
		return
	}
	if req.Method == http.MethodConnect {
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		p.run.join(bufConn{c, br}, rc)
		_ = c.Close()
		return
	}
	// Plain HTTP: one request per connection, in origin form, so the next
	// request (maybe to another host) comes on a new connection.
	defer func() { _ = rc.Close(); _ = c.Close() }()
	req.Header.Del("Proxy-Connection")
	req.Header.Del("Proxy-Authorization")
	req.Close = true
	if err := req.Write(countWriter{w: rc, n: &p.run.rx}); err != nil {
		reply(http.StatusBadGateway, "kild connect: sending the request to "+net.JoinHostPort(host, port)+": "+err.Error())
		return
	}
	_, _ = io.Copy(countWriter{w: c, n: &p.run.tx}, rc)
}

// socks answers a SOCKS5 CONNECT without authentication (RFC 1928).
func (p *localProxy) socks(c net.Conn, br *bufio.Reader) {
	defer func() { _ = c.Close() }()
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return
	}
	if _, err := io.ReadFull(br, make([]byte, hdr[1])); err != nil { // the offered methods: we take "none"
		return
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return
	}
	var req [4]byte
	if _, err := io.ReadFull(br, req[:]); err != nil {
		return
	}
	fail := func(code byte) { _, _ = c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0}) }
	if req[1] != 1 { // CONNECT only
		fail(7)
		return
	}
	var host string
	switch req[3] {
	case 1, 4:
		ip := make(net.IP, map[byte]int{1: 4, 4: 16}[req[3]])
		if _, err := io.ReadFull(br, ip); err != nil {
			return
		}
		host = ip.String()
	case 3:
		n, err := br.ReadByte()
		if err != nil {
			return
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = string(b)
	default:
		fail(8)
		return
	}
	var pb [2]byte
	if _, err := io.ReadFull(br, pb[:]); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	rc, err := p.dial(host, int(binary.BigEndian.Uint16(pb[:])))
	if err != nil {
		fail(5) // connection refused; the reason is the gateway's, and SOCKS has no room for text
		p.run.say(gWarn, fmt.Sprintf("%s: %v", host, err))
		return
	}
	if _, err := c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		_ = rc.Close()
		return
	}
	p.run.join(bufConn{c, br}, rc)
}

// runningProxy finds the local proxy of a running http-mode session (the
// newest, or the one for env) from the state files.
func runningProxy(dir, env string, alive func(addr string) bool) (connectState, error) {
	entries, _ := os.ReadDir(dir)
	var best connectState
	var bestAt time.Time
	for _, en := range entries {
		b, err := os.ReadFile(filepath.Join(dir, en.Name()))
		var st connectState
		if err != nil || json.Unmarshal(b, &st) != nil || st.Proxy == "" || (env != "" && !strings.EqualFold(st.Env, env)) || !alive(st.Proxy) {
			continue
		}
		if fi, err := en.Info(); err == nil && fi.ModTime().After(bestAt) {
			best, bestAt = st, fi.ModTime()
		}
	}
	if best.Proxy == "" {
		e := &cliError{What: "No kild connect proxy is running", Why: "The proxy runs while kild connect --mode http does, in another terminal.",
			Fix: "Start it there first, then run this again:", Cmd: "kild connect <environment> --mode http", Code: "no_proxy"}
		if env != "" {
			e.What, e.Cmd = "No kild connect proxy is running for "+env, "kild connect "+env+" --mode http"
		}
		return best, e
	}
	return best, nil
}

// connectEnvCmd is kild connect env.
func connectEnvCmd() *cobra.Command {
	var shell string
	cmd := &cobra.Command{Use: "env [environment]", Short: "Print the exports that point programs at kild connect's local proxy (http mode)",
		Long: `Prints HTTP_PROXY, HTTPS_PROXY, ALL_PROXY and NO_PROXY for the local proxy of a running
kild connect --mode http (the newest one, or the environment's), so programs in this shell reach
.internal names: curl http://web.internal:3000, psql -h db.internal. Addresses outside the
environment go out directly.`,
		Example: `  eval "$(kild connect env)"
  eval "$(kild connect env staging)"
  kild connect env --shell fish | source
  kild connect env --shell powershell | Invoke-Expression`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			alive := func(addr string) bool {
				c, err := net.DialTimeout("tcp", addr, time.Second)
				if err == nil {
					_ = c.Close()
				}
				return err == nil
			}
			st, err := runningProxy(connectDir(), firstOr(args, ""), alive)
			if err != nil {
				return err
			}
			if flagJSON {
				out := map[string]string{"proxy": st.Proxy, "environment": st.Env}
				for _, kv := range proxyEnv(st.Proxy) {
					out[kv[0]] = kv[1]
				}
				return printJSON(out)
			}
			s, err := envLines(st.Proxy, cmp.Or(shell, defaultShell()))
			if err != nil {
				return err
			}
			_, err = io.WriteString(os.Stdout, s)
			return err
		}}
	cmd.Flags().StringVar(&shell, "shell", "", "sh (also bash and zsh), fish, powershell or cmd (default: this system's)")
	return cmd
}
