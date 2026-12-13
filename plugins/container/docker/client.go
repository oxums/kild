package docker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

// client is a thin Docker Engine API client: plain net/http over the daemon's
// socket, pinned to one API version (the URL prefix /v<version>). It speaks
// only the calls c/docker needs. See docker.go for why it is not the moby client.
type client struct {
	endpoint string // what we connected to, for messages
	base     string // "http://docker/v1.41"
	dial     func(ctx context.Context) (net.Conn, error)
	http     *http.Client // non-streaming calls, with the request timeout
	stream   *http.Client // logs, events, stats: no timeout
}

// apiError is a non-2xx answer from the daemon.
type apiError struct {
	Status int
	Msg    string
}

func (e *apiError) Error() string { return fmt.Sprintf("%s (HTTP %d)", e.Msg, e.Status) }

func isStatus(err error, code int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == code
}

// candidates are the sockets "auto" tries, in order (docs/05-runtime-backends.md).
func candidates() []string {
	xdg := os.Getenv("XDG_RUNTIME_DIR")
	if xdg == "" {
		xdg = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	return []string{"unix:///var/run/docker.sock", "unix:///run/podman/podman.sock", "unix://" + xdg + "/podman/podman.sock"}
}

// resolveEndpoint turns "auto" into the first socket that exists.
func resolveEndpoint(want string) (string, error) {
	if want != "" && want != "auto" {
		return want, nil
	}
	var tried []string
	for _, c := range candidates() {
		p := strings.TrimPrefix(c, "unix://")
		if _, err := os.Stat(p); err == nil {
			return c, nil
		}
		tried = append(tried, p)
	}
	return "", fmt.Errorf("no Docker or Podman socket found (looked for %s). Start one: "+
		"Docker: `sudo systemctl enable --now docker`; rootful Podman: `sudo systemctl enable --now podman.socket`; "+
		"rootless Podman, as the user Kild runs as: `systemctl --user enable --now podman.socket` and `sudo loginctl enable-linger $USER`. "+
		"Or set endpoint to unix:///path/to/socket, tcp://host:2376 or ssh://user@host", strings.Join(tried, ", "))
}

// newClient builds a client for endpoint (unix://, tcp:// with TLS, ssh://).
func newClient(endpoint string, c *Config) (*client, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("endpoint %q is not a URL (%v). Use unix:///var/run/docker.sock, tcp://host:2376 or ssh://user@host", endpoint, err)
	}
	connectTimeout := time.Duration(c.ConnectTimeoutMs) * time.Millisecond
	cl := &client{endpoint: endpoint, base: "http://docker/v" + c.APIVersion}
	switch u.Scheme {
	case "unix":
		p := u.Path
		cl.dial = func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{Timeout: connectTimeout}).DialContext(ctx, "unix", p)
		}
	case "tcp":
		tc, err := tlsConfig(u.Hostname(), c)
		if err != nil {
			return nil, err
		}
		host := u.Host
		// HTTP over a TLS connection we dial ourselves: one code path for every
		// transport, hijacked exec streams included.
		cl.dial = func(ctx context.Context) (net.Conn, error) {
			return (&tls.Dialer{NetDialer: &net.Dialer{Timeout: connectTimeout}, Config: tc}).DialContext(ctx, "tcp", host)
		}
	case "ssh":
		args := append([]string{}, c.SSHArgs...)
		if u.Port() != "" {
			args = append(args, "-p", u.Port())
		}
		target := u.Hostname()
		if u.User != nil {
			target = u.User.Username() + "@" + target
		}
		args = append(args, "--", target)
		args = append(args, strings.Fields(c.SSHRemoteCommand)...)
		cl.dial = func(context.Context) (net.Conn, error) { return dialSSH(c.SSHCommand, args) }
	default:
		return nil, fmt.Errorf("endpoint scheme %q is not supported: use unix://, tcp:// (with TLS client certificates) or ssh://", u.Scheme)
	}
	tr := &http.Transport{
		DialContext:     func(ctx context.Context, _, _ string) (net.Conn, error) { return cl.dial(ctx) },
		MaxIdleConns:    16,
		IdleConnTimeout: time.Duration(c.IdleConnMs) * time.Millisecond,
	}
	cl.http = &http.Client{Transport: tr, Timeout: time.Duration(c.RequestTimeoutMs) * time.Millisecond}
	cl.stream = &http.Client{Transport: tr}
	return cl, nil
}

// tlsConfig requires a client certificate: an unauthenticated TCP socket gives
// anyone on the network root on the daemon's host.
func tlsConfig(host string, c *Config) (*tls.Config, error) {
	if strings.TrimSpace(c.TLSCert) == "" || strings.TrimSpace(c.TLSKey) == "" {
		return nil, errors.New("a tcp:// endpoint needs a TLS client certificate and key (tlsCert, tlsKey): a plain TCP Docker socket gives anyone who can reach it root on that host. " +
			"Protect the daemon as in https://docs.docker.com/engine/security/protect-access/ (dockerd --tlsverify --tlscacert=ca.pem --tlscert=server-cert.pem --tlskey=server-key.pem -H=0.0.0.0:2376), " +
			"then paste ca.pem, cert.pem and key.pem here, or use ssh://user@host instead")
	}
	cert, err := tls.X509KeyPair([]byte(c.TLSCert), []byte(c.TLSKey))
	if err != nil {
		return nil, fmt.Errorf("the TLS client certificate or key is not valid PEM (%v): paste the whole cert.pem and key.pem, BEGIN and END lines included", err)
	}
	tc := &tls.Config{Certificates: []tls.Certificate{cert}, ServerName: host, MinVersion: tls.VersionTLS12}
	if c.TLSServerName != "" {
		tc.ServerName = c.TLSServerName
	}
	if strings.TrimSpace(c.TLSCA) != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(c.TLSCA)) {
			return nil, errors.New("the TLS CA (tlsCA) has no PEM certificate: paste the daemon's ca.pem")
		}
		tc.RootCAs = pool
	}
	return tc, nil
}

// sshConn is one `ssh host docker system dial-stdio` process used as a
// connection, the way the docker CLI reaches ssh:// hosts.
type sshConn struct {
	cmd *exec.Cmd
	io.Reader
	io.WriteCloser
	stderr *bytes.Buffer
}

func dialSSH(bin string, args []string) (net.Conn, error) {
	cmd := exec.Command(bin, args...) //nolint:gosec // the admin's configured ssh command
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w. Install the OpenSSH client (apt-get install -y openssh-client) or set sshCommand", bin, err)
	}
	return &sshConn{cmd: cmd, Reader: out, WriteCloser: in, stderr: &stderr}, nil
}

func (s *sshConn) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	if err == io.EOF && n == 0 && s.stderr.Len() > 0 {
		return 0, fmt.Errorf("ssh: %s", strings.TrimSpace(s.stderr.String()))
	}
	return n, err
}

func (s *sshConn) Close() error {
	_ = s.WriteCloser.Close()
	_ = s.cmd.Process.Kill()
	_ = s.cmd.Wait()
	return nil
}

// CloseWrite ends stdin for hijacked exec streams.
func (s *sshConn) CloseWrite() error { return s.WriteCloser.Close() }

func (s *sshConn) LocalAddr() net.Addr              { return sshAddr{} }
func (s *sshConn) RemoteAddr() net.Addr             { return sshAddr{} }
func (s *sshConn) SetDeadline(time.Time) error      { return nil }
func (s *sshConn) SetReadDeadline(time.Time) error  { return nil }
func (s *sshConn) SetWriteDeadline(time.Time) error { return nil }

type sshAddr struct{}

func (sshAddr) Network() string { return "ssh" }
func (sshAddr) String() string  { return "ssh" }

// request builds a versioned (or, with a leading "!", unversioned) request.
func (c *client) request(ctx context.Context, method, path string, q url.Values, body any) (*http.Request, error) {
	u := c.base + path
	if p, ok := strings.CutPrefix(path, "!"); ok {
		u = "http://docker" + p
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case io.Reader:
		rd = b
	default:
		data, err := json.Marshal(b)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		if _, ok := body.(io.Reader); ok {
			req.Header.Set("Content-Type", "application/x-tar")
		} else {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	return req, nil
}

// do runs a call and decodes a JSON answer into out (when not nil).
func (c *client) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	res, err := c.send(ctx, c.http, method, path, q, body, nil)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if out == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// send runs a call and returns the response for the caller to read; non-2xx
// answers become apiErrors.
func (c *client) send(ctx context.Context, hc *http.Client, method, path string, q url.Values, body any, hdr http.Header) (*http.Response, error) {
	req, err := c.request(ctx, method, path, q, body)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, explainTransport(c.endpoint, err)
	}
	if res.StatusCode >= 300 {
		defer func() { _ = res.Body.Close() }()
		data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		var m struct {
			Message string `json:"message"`
			Cause   string `json:"cause"`
		}
		msg := strings.TrimSpace(string(data))
		if json.Unmarshal(data, &m) == nil && m.Message != "" {
			msg = m.Message
		}
		return nil, &apiError{Status: res.StatusCode, Msg: msg}
	}
	return res, nil
}

// hijack sends a request and takes over the connection, for exec streams that
// carry stdin. Docker answers 101 UPGRADED; older Podman answers 200 and
// streams anyway: both leave the raw stream on the connection.
func (c *client) hijack(ctx context.Context, path string, body any) (net.Conn, *bufio.Reader, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, nil, explainTransport(c.endpoint, err)
	}
	req, err := c.request(ctx, http.MethodPost, path, nil, body)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, nil, explainTransport(c.endpoint, err)
	}
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, nil, explainTransport(c.endpoint, err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols && res.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		_ = conn.Close()
		return nil, nil, &apiError{Status: res.StatusCode, Msg: strings.TrimSpace(string(data))}
	}
	return conn, br, nil
}

// demux reads Docker's multiplexed stream (8-byte frames: stream, 0, 0, 0,
// big-endian length) and calls out per frame. stream is 1 stdout, 2 stderr.
func demux(r io.Reader, out func(stream byte, p []byte) error) error {
	var hdr [8]byte
	buf := make([]byte, 32<<10)
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		n := int(binary.BigEndian.Uint32(hdr[4:]))
		if n > len(buf) {
			buf = make([]byte, n)
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		if err := out(hdr[0], buf[:n]); err != nil {
			return err
		}
	}
}

// explainTransport turns a socket error into what happened, why and the fix.
func explainTransport(endpoint string, err error) error {
	msg := err.Error()
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded) && !strings.Contains(msg, "dial"):
		return err
	case strings.Contains(msg, "permission denied"):
		return fmt.Errorf("no permission to use %s (%v). Access to this socket is root-equivalent on the host. Docker: add Kild's user to the docker group "+
			"(`sudo usermod -aG docker kild`, then restart Kild); rootful Podman: run Kild as root or point endpoint at rootless Podman "+
			"(unix://$XDG_RUNTIME_DIR/podman/podman.sock)", endpoint, err)
	case strings.Contains(msg, "no such file") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "cannot find the file"):
		return fmt.Errorf("nothing is listening on %s (%v). Start the daemon: Docker `sudo systemctl enable --now docker`; rootful Podman "+
			"`sudo systemctl enable --now podman.socket`; rootless Podman `systemctl --user enable --now podman.socket` (and `sudo loginctl enable-linger $USER` so it survives logout)", endpoint, err)
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline"):
		return fmt.Errorf("%s did not answer in time (%v). Check the daemon: `systemctl status docker` or `systemctl status podman.socket`, and for tcp:// or ssh:// that the host is reachable", endpoint, err)
	case strings.Contains(msg, "certificate"):
		return fmt.Errorf("TLS with %s failed (%v). Check tlsCA matches the daemon's CA, and tlsServerName the name in its certificate", endpoint, err)
	case strings.HasPrefix(msg, "ssh:"):
		return fmt.Errorf("%s: %v. Check `ssh <host> docker version` works non-interactively as Kild's user (keys in ~/.ssh, host in known_hosts); for Podman set sshRemoteCommand to `podman system dial-stdio`", endpoint, err)
	}
	return fmt.Errorf("talking to %s: %w", endpoint, err)
}
