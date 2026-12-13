package fake

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	"github.com/lu2000luk/kild/sdk/go/fsroot"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

// Each fake workload gets a small, real directory tree (under the state
// directory, else a temp directory), seeded with the files its pretend shell
// shows, so the file browser and SFTP have something to work on.
var seed = map[string]string{
	"app/package.json":    "{\n  \"name\": \"app\",\n  \"scripts\": { \"start\": \"node server.js\" }\n}\n",
	"app/server.js":       "const http = require('http');\nhttp.createServer((_, res) => res.end('hello')).listen(process.env.PORT || 3000);\n",
	"app/Dockerfile":      "FROM node:22-alpine\nWORKDIR /app\nCOPY . .\nCMD [\"node\", \"server.js\"]\n",
	"app/src/index.ts":    "export const hello = () => 'world';\n",
	"app/public/index.md": "# Hello from a fake workload\n",
	"etc/hostname":        "",
	"etc/os-release":      "NAME=\"Kild fake\"\nID=fake\n",
	"tmp/.keep":           "",
}

var fakeFS sync.Mutex // seeding

func (b *backend) treeDir(handle string) (string, error) {
	base := b.env.StateDir
	if base == "" {
		base = filepath.Join(os.TempDir(), "kild-fake-container")
	}
	dir := filepath.Join(base, "files", url.PathEscape(handle))
	fakeFS.Lock()
	defer fakeFS.Unlock()
	if _, err := os.Stat(dir); err == nil {
		return dir, nil
	}
	for name, body := range seed {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", err
		}
		if name == "etc/hostname" {
			body = handle + "\n"
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			return "", err
		}
	}
	for _, d := range fsroot.WorkloadSpecial {
		_ = os.MkdirAll(filepath.Join(dir, d[1:]), 0o755)
	}
	return dir, nil
}

func (b *backend) openTree(_ context.Context, handle string) (*fsroot.Tree, error) {
	b.mu.Lock()
	w, err := b.get(handle)
	b.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if st, _ := w.state(time.Now()); st != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload is %s, not running", st))
	}
	dir, err := b.treeDir(handle)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return fsroot.Open(dir, fsroot.Options{Special: fsroot.WorkloadSpecial})
}

func (b *backend) Files(ctx context.Context, req *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	return fsroot.Files(ctx, b.openTree, req)
}

func (b *backend) ReadFile(ctx context.Context, req *connect.Request[filesv1.ReadFileRequest], stream *connect.ServerStream[filesv1.ReadFileResponse]) error {
	return fsroot.ReadFile(ctx, b.openTree, req, stream)
}

func (b *backend) WriteFile(ctx context.Context, stream *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	return fsroot.WriteFile(ctx, b.openTree, stream)
}

// PortForward dials on this machine: the fake's "workload network" is the
// host's loopback, so a forward to port 5432 reaches a local 5432.
func (b *backend) PortForward(ctx context.Context, stream *connect.BidiStream[containerv1.PortForwardRequest, containerv1.PortForwardResponse]) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil || start.Port == 0 || start.Port > 65535 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first PortForward message must be start with a port"))
	}
	b.mu.Lock()
	w, err := b.get(start.Handle)
	b.mu.Unlock()
	if err != nil {
		return err
	}
	if st, _ := w.state(time.Now()); st != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload is %s, not running", st))
	}
	host := start.Host
	if host == "" {
		host = "127.0.0.1"
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(start.Port))))
	if err != nil {
		if !declares(w.spec, start.Port) || start.Host != "" {
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("nothing answers on %s:%d inside the workload: %w", host, start.Port, err))
		}
		conn = pretendHTTP(w.Handle) // a port the spec declares answers like the pretend app would
	}
	return portfwd.Pipe(ctx, conn, stream)
}

func declares(spec *containerv1.WorkloadSpec, port uint32) bool {
	for _, p := range spec.GetPorts() {
		if p.Port == port {
			return true
		}
	}
	return false
}

// pretendHTTP answers one HTTP request on an in-memory connection.
func pretendHTTP(handle string) net.Conn {
	client, server := net.Pipe()
	go func() {
		defer func() { _ = server.Close() }()
		buf := make([]byte, 4096)
		_ = server.SetDeadline(time.Now().Add(30 * time.Second))
		if _, err := server.Read(buf); err != nil {
			return
		}
		body := "hello from " + handle + "\n"
		_, _ = fmt.Fprintf(server, "HTTP/1.0 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	}()
	return client
}
