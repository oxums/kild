package docker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

// PortForward has no Engine API call (Docker and Podman forward only
// published ports). Two ways in, both dialling from inside the workload's
// network namespace so 127.0.0.1 and the environment's .internal names work:
//  1. exec a relay the image already has (nc, busybox nc, socat): no extra image;
//  2. if it has none, exec the relay in a helper container that shares the
//     workload's network namespace (portForwardImage, busybox by default),
//     created once per workload and removed with it.
//
// Dialling the container IP from Kild's own process is not used: it fails on
// Docker Desktop, rootless Podman and remote daemons.

const (
	labelHelperOf = "kild.helper-of"         // the workload a helper serves
	labelHelperBy = "kild.helper-managed-by" // = ID; not kild.managed-by, so helpers are never listed as workloads
	labelHelperAt = "kild.helper-target-started"
)

var hostPattern = regexp.MustCompile(`^[A-Za-z0-9_.:][A-Za-z0-9_.:-]{0,252}$`) // no leading "-": it would be an option to the relay

func (b *backend) PortForward(ctx context.Context, stream *connect.BidiStream[containerv1.PortForwardRequest, containerv1.PortForwardResponse]) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil || start.Port == 0 || start.Port > 65535 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first PortForward message must be start with a port (1-65535)"))
	}
	host := cmpOr(start.Host, "127.0.0.1")
	if !hostPattern.MatchString(host) {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("host %q is not a host name or address", start.Host))
	}
	ins, err := b.inspect(ctx, start.Handle)
	if err != nil {
		return notFound(start.Handle, err)
	}
	if ins.State.Status != "running" {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s is not running: start it to forward a port", start.Handle))
	}
	r, err := b.relay(ctx, start.Handle, start.Handle, host, start.Port)
	if errors.Is(err, errNoRelay) {
		r, err = b.helperRelay(ctx, start.Handle, ins.State.StartedAt, host, start.Port)
	}
	if err != nil {
		return err
	}
	err = portfwd.Pipe(ctx, r, stream)
	// shortcut: the daemon has no exec kill; closing stdin ends nc/socat once the peer or the pipe closes, which covers TCP clients.
	if rerr := r.wait(); rerr != nil && err == nil {
		return rerr
	}
	return err
}

var errNoRelay = errors.New("no relay tool in the image")

// relayConn is an exec's hijacked stream: writes go to the relay's stdin,
// reads come from its demultiplexed stdout.
type relayConn struct {
	net.Conn
	out    *io.PipeReader
	done   chan struct{}
	mu     sync.Mutex
	stderr strings.Builder
	waitFn func() error
}

func (r *relayConn) Read(p []byte) (int, error) { return r.out.Read(p) }

func (r *relayConn) CloseWrite() error {
	if cw, ok := r.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (r *relayConn) errText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(r.stderr.String())
}

func (r *relayConn) wait() error { return r.waitFn() }

// relay tries each portForwardTools template inside container. errNoRelay:
// none is installed.
func (b *backend) relay(ctx context.Context, container, workload, host string, port uint32) (*relayConn, error) {
	c := b.cfg.Get()
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	for _, tpl := range c.PortForwardTools {
		argv := strings.Fields(strings.NewReplacer("{host}", host, "{port}", strconv.FormatUint(uint64(port), 10)).Replace(tpl))
		if len(argv) == 0 {
			continue
		}
		var created struct {
			ID string `json:"Id"`
		}
		if err := cl.do(ctx, "POST", "/containers/"+url.PathEscape(container)+"/exec", nil,
			map[string]any{"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Cmd": argv}, &created); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("exec in %s: %w", container, err))
		}
		conn, br, err := cl.hijack(ctx, "/exec/"+created.ID+"/start", map[string]any{"Detach": false, "Tty": false})
		if err != nil {
			if notFoundExec(err.Error()) {
				continue
			}
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		r := b.startRelay(conn, br)
		code := int32(-1)
		r.waitFn = func() error {
			<-r.done
			code = b.execExit(context.WithoutCancel(ctx), cl, created.ID)
			if code != 0 && code != -1 {
				return connect.NewError(connect.CodeUnavailable, fmt.Errorf("could not reach %s:%d from workload %s (%s exited with %d: %s)", host, port, workload, argv[0], code, cmpOr(r.errText(), "no message")))
			}
			return nil
		}
		// A missing tool fails while the daemon starts the exec (Docker keeps
		// the stream open with stdin attached, so ask the daemon); a relay that
		// cannot connect exits within moments of starting. Either is an error
		// now rather than a stream that ends empty. Docker marks an exec exited
		// only after up to 2 s spent waiting for its attached stdin
		// (daemon/monitor.go), so there a refused port ends the stream with
		// Unavailable instead.
		exit, ok := b.execState(ctx, cl, created.ID, time.Duration(c.ExecExitWaitMs)*time.Millisecond, true)
		if ok && exit == nil {
			time.Sleep(time.Duration(c.PortForwardSettleMs) * time.Millisecond)
			exit, ok = b.execState(ctx, cl, created.ID, 0, false)
		}
		if ctx.Err() != nil {
			_ = conn.Close()
			return nil, ctx.Err()
		}
		if !ok || exit == nil {
			return r, nil
		}
		code = int32(*exit) //nolint:gosec // exit codes fit
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		out, _ := io.ReadAll(io.LimitReader(r.out, 4096)) // the daemon's or the tool's message
		_ = conn.Close()
		msg := strings.TrimSpace(string(out) + " " + r.errText())
		switch {
		case code == 126 || code == 127 || notFoundExec(msg):
			continue
		case code == 0:
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s:%d closed the connection at once", host, port))
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("nothing accepted a connection on %s:%d inside workload %s (%s exited with %d: %s). "+
			"Check the service listens on that port, and on 0.0.0.0 or 127.0.0.1 rather than another address", host, port, workload, argv[0], code, cmpOr(msg, "no message")))
	}
	return nil, errNoRelay
}

// execState polls an exec until it runs with a process or has exited, for up
// to wait. exit is its code once ended; ok is false if the daemon did not say.
func (b *backend) execState(ctx context.Context, cl *client, id string, wait time.Duration, untilStarted bool) (exit *int, ok bool) {
	deadline := time.Now().Add(wait)
	for {
		var st struct {
			Running  bool `json:"Running"`
			Pid      int  `json:"Pid"`
			ExitCode *int `json:"ExitCode"`
		}
		if err := cl.do(ctx, "GET", "/exec/"+id+"/json", nil, nil, &st); err != nil {
			return nil, false
		}
		if !st.Running && st.ExitCode != nil && (st.Pid > 0 || *st.ExitCode != 0) { // Podman can say 0 before the process starts
			return st.ExitCode, true
		}
		if !untilStarted || st.Running && st.Pid > 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return nil, true
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (b *backend) startRelay(conn net.Conn, br *bufio.Reader) *relayConn {
	pr, pw := io.Pipe()
	r := &relayConn{Conn: conn, out: pr, done: make(chan struct{})}
	go func() {
		err := demux(br, func(s byte, p []byte) error {
			if s == 2 {
				r.mu.Lock()
				if r.stderr.Len() < 4096 {
					r.stderr.Write(p)
				}
				r.mu.Unlock()
				return nil
			}
			_, werr := pw.Write(p)
			return werr
		})
		_ = pw.CloseWithError(err)
		close(r.done)
	}()
	return r
}

// helperRelay runs the relay in the workload's helper, (re)creating it when
// missing or when the workload restarted since (its namespace is then gone).
func (b *backend) helperRelay(ctx context.Context, handle, startedAt, host string, port uint32) (*relayConn, error) {
	c := b.cfg.Get()
	if c.PortForwardImage == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s has no relay tool (%s) and the port-forward helper is off. "+
			"Install one in the image (apk add busybox-extras, apt-get install netcat-openbsd), or set portForwardImage (for example docker.io/library/busybox:1.37) in this component's settings",
			handle, strings.Join(c.PortForwardTools, ", ")))
	}
	name, err := b.ensureHelper(ctx, handle, startedAt)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("workload %s has no relay tool and the port-forward helper %s could not start: %w. "+
			"Mirror the image to a registry the daemon reaches and set portForwardImage, or install nc in the workload's image", handle, c.PortForwardImage, err))
	}
	r, err := b.relay(ctx, name, handle, host, port)
	if errors.Is(err, errNoRelay) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the helper image %s has none of %s: set portForwardImage to an image with nc (busybox has it)",
			c.PortForwardImage, strings.Join(c.PortForwardTools, ", ")))
	}
	return r, err
}

func (b *backend) helperName(handle string) string { return handle + "-portfwd" } // handles carry namePrefix already

func (b *backend) ensureHelper(ctx context.Context, handle, startedAt string) (string, error) {
	c := b.cfg.Get()
	cl, err := b.conn()
	if err != nil {
		return "", err
	}
	// Two connections at once would both find none and both make one, and the
	// second would fail or remove the first one's.
	b.helperMu.Lock()
	defer b.helperMu.Unlock()
	name := b.helperName(handle)
	var ins struct {
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	err = cl.do(ctx, "GET", "/containers/"+url.PathEscape(name)+"/json", nil, nil, &ins)
	switch {
	case err == nil && ins.Config.Labels[labelHelperBy] != ID:
		return "", fmt.Errorf("a container named %s exists that Kild did not create; rename or remove it (docker rm %s) if it is not needed", name, name)
	case err == nil && ins.State.Running && ins.Config.Labels[labelHelperAt] == startedAt:
		return name, nil
	case err == nil:
		_ = cl.do(ctx, "DELETE", "/containers/"+url.PathEscape(name), url.Values{"force": {"1"}}, nil, nil)
	case !isStatus(err, http.StatusNotFound):
		return "", err
	}
	if err := b.ensureImage(ctx, cl, c.PortForwardImage, "", handle, true, nil); err != nil {
		return "", err
	}
	pids := int64(32)
	body := map[string]any{
		"Image": c.PortForwardImage, "Cmd": []string{"sleep", "2147483647"}, "User": "65534:65534",
		"Labels": map[string]string{labelHelperBy: ID, labelInstance: b.env.InstanceID, labelHelperOf: handle, labelHelperAt: startedAt},
		"HostConfig": map[string]any{
			"NetworkMode": "container:" + handle, "CapDrop": []string{"ALL"}, "SecurityOpt": []string{"no-new-privileges"},
			"ReadonlyRootfs": true, "Memory": int64(32 << 20), "PidsLimit": pids, "AutoRemove": false,
			"LogConfig": logConfig{Type: "none"},
		},
	}
	if err := cl.do(ctx, "POST", "/containers/create", url.Values{"name": {name}}, body, nil); err != nil {
		return "", err
	}
	if err := cl.do(ctx, "POST", "/containers/"+url.PathEscape(name)+"/start", nil, nil, nil); err != nil {
		_ = cl.do(context.WithoutCancel(ctx), "DELETE", "/containers/"+url.PathEscape(name), url.Values{"force": {"1"}}, nil, nil)
		return "", err
	}
	b.sysLog(handle, "started port-forward helper "+name)
	return name, nil
}

// removeHelper drops handle's helper, if any.
func (b *backend) removeHelper(ctx context.Context, cl *client, handle string) {
	name := b.helperName(handle)
	var ins struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if cl.do(ctx, "GET", "/containers/"+url.PathEscape(name)+"/json", nil, nil, &ins) != nil || ins.Config.Labels[labelHelperBy] != ID {
		return
	}
	_ = cl.do(context.WithoutCancel(ctx), "DELETE", "/containers/"+url.PathEscape(name), url.Values{"force": {"1"}}, nil, nil)
}

// sweepHelpers removes helpers of this instance whose workload is gone (it was
// deleted while Kild was down).
func (b *backend) sweepHelpers(ctx context.Context) {
	cl, err := b.conn()
	if err != nil {
		return
	}
	f, _ := json.Marshal(map[string][]string{"label": {labelHelperBy + "=" + ID, labelInstance + "=" + b.env.InstanceID}})
	var list []struct {
		ID     string            `json:"Id"`
		Labels map[string]string `json:"Labels"`
	}
	if cl.do(ctx, "GET", "/containers/json", url.Values{"all": {"1"}, "filters": {string(f)}}, nil, &list) != nil {
		return
	}
	for _, h := range list {
		if _, err := b.describe(ctx, h.Labels[labelHelperOf]); isStatus(err, http.StatusNotFound) || errors.Is(err, errNotManaged) {
			_ = cl.do(ctx, "DELETE", "/containers/"+h.ID, url.Values{"force": {"1"}}, nil, nil)
		}
	}
}
