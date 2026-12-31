// Package fxlink is the sandbox's end of the connection between fx (fx.sh) and
// Kild (core/coding, D457): a small program that runs as fx's parent.
//
// Kild starts it with one exec, and the exec's standard input and output are
// the connection: HTTP/2, with Kild as the server. So fx reaches its model on
// every backend, node and network setting without a hole in the sandbox's
// network, an address or a certificate, as programs in a BuildKit build reach
// its gateway over their own standard input and output. The helper asks what
// to run, listens on 127.0.0.1 for fx's model requests and passes them on,
// gives fx what Kild tells it, sends back what fx prints, and ends fx when
// Kild says so or is gone. It decides nothing: whoever can touch it can touch
// fx too, so all limits are on Kild's side.
package fxlink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// What Kild serves to the helper.
const (
	PathRun    = "/run"    // GET: what to run
	PathInput  = "/input"  // GET: what fx reads, as it comes; its end is the end of fx's input
	PathOutput = "/output" // POST: what fx prints; answered once Kild has read all of it
	PathStop   = "/stop"   // GET: answered when fx has to end
	PathModel  = "/v1/chat/completions"
)

// Trouble is the helper's exit code when fx did not start or could not be heard to its end.
const Trouble = 125

// Base stands for the model's address in Run.Files.
const Base = "{{base}}"

// Run is what to run.
type Run struct {
	Args    []string          `json:"args"`
	Env     []string          `json:"env"` // on top of the helper's own
	Dir     string            `json:"dir"`
	Files   map[string]string `json:"files"`   // written first, by path, for this user alone
	Port    int               `json:"port"`    // on 127.0.0.1; any other when it is taken
	AtOnce  int               `json:"atOnce"`  // model requests on their way to Kild; the others wait here
	GraceMs int               `json:"graceMs"` // from the request to end until the end
}

// Help runs what the other end of in and out says and returns its exit code.
// silence is how long that end may give no sign of life.
func Help(in io.Reader, out, errs io.Writer, silence time.Duration) int {
	code, err := help(in, out, errs, silence)
	if err != nil {
		_, _ = fmt.Fprintln(errs, "kild-fx:", err)
	}
	return code
}

func help(in io.Reader, out, errs io.Writer, silence time.Duration) (int, error) {
	kild, err := Dial(in, out, silence)
	if err != nil {
		return Trouble, fmt.Errorf("no connection to Kild: %w", err)
	}
	var r Run
	if err := ask(kild, http.MethodGet, PathRun, nil, &r); err != nil {
		return Trouble, fmt.Errorf("Kild did not say what to run: %w", err) //nolint:staticcheck // a name
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(r.Port)))
	if err != nil {
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return Trouble, fmt.Errorf("could not listen on 127.0.0.1: %w", err)
		}
	}
	srv := &http.Server{Handler: relay(kild, r.AtOnce), ReadHeaderTimeout: silence, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	for name, text := range r.Files {
		if err := write(name, strings.ReplaceAll(text, Base, "http://"+ln.Addr().String()+"/v1")); err != nil {
			return Trouble, err
		}
	}

	cmd := exec.Command(r.Args[0], r.Args[1:]...) //nolint:gosec // what Kild says
	said, print := io.Pipe()
	cmd.Dir, cmd.Env = r.Dir, append(os.Environ(), r.Env...)
	cmd.Stdout, cmd.Stderr = print, struct{ io.Writer }{errs} // pipes, never the helper's own: what fx leaves running may keep them open
	cmd.WaitDelay = 2 * time.Second
	told, err := cmd.StdinPipe()
	if err != nil {
		return Trouble, err
	}
	if err := cmd.Start(); err != nil {
		return Trouble, err
	}
	go func() {
		_ = ask(kild, http.MethodGet, PathInput, nil, told) // an error is an fx that ended, or a Kild that is gone: that ends fx below
		_ = told.Close()
	}()
	heard := make(chan error, 1)
	go func() {
		err := ask(kild, http.MethodPost, PathOutput, said, nil)
		_, _ = io.Copy(io.Discard, said) // it must not wait for a reader that is gone
		heard <- err
	}()
	go func() {
		_ = ask(kild, http.MethodGet, PathStop, nil, nil) // an error is a Kild that is gone
		_ = cmd.Process.Signal(syscall.SIGTERM)           // fx ends its own commands, then itself
		time.Sleep(time.Duration(r.GraceMs) * time.Millisecond)
		_ = cmd.Process.Kill()
	}()
	err = cmd.Wait()
	_ = print.Close()
	if err := <-heard; err != nil {
		return Trouble, fmt.Errorf("the connection to Kild broke: %w", err)
	}
	if st, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && st.Signaled() {
		return 128 + int(st.Signal()), nil
	}
	if code := cmd.ProcessState.ExitCode(); code >= 0 {
		return code, nil
	}
	return Trouble, err
}

// Dial makes in and out one HTTP/2 connection.
func Dial(in io.Reader, out io.Writer, silence time.Duration) (http.RoundTripper, error) {
	near, far := net.Pipe()
	go func() { _, _ = io.Copy(far, in); _ = far.Close() }()
	go func() { _, _ = io.Copy(out, far); _ = far.Close() }()
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	tr := &http.Transport{Protocols: &p, DisableCompression: true, HTTP2: &http.HTTP2Config{SendPingTimeout: silence / 2, PingTimeout: silence / 2},
		DialContext: func(context.Context, string, string) (net.Conn, error) { return near, nil }}
	return tr.NewClientConn(context.Background(), "http", "kild:80")
}

// ask reads the answer into a writer as it comes, or into what it is JSON of.
func ask(kild http.RoundTripper, method, path string, body io.Reader, into any) error {
	req, err := http.NewRequest(method, "http://kild"+path, body)
	if err != nil {
		return err
	}
	res, err := kild.RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if w, ok := into.(io.Writer); ok && res.StatusCode == http.StatusOK {
		_, err := io.Copy(w, res.Body)
		return err
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return errors.New(res.Status + ": " + string(bytes.TrimSpace(b)))
	}
	if into == nil {
		return nil
	}
	return json.Unmarshal(b, into)
}

// relay passes model requests on, and nothing else.
func relay(kild http.RoundTripper, atOnce int) http.Handler {
	proxy := &httputil.ReverseProxy{Transport: kild, FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0),
		Rewrite: func(p *httputil.ProxyRequest) { p.Out.URL.Scheme, p.Out.URL.Host = "http", "kild" }}
	places := make(chan struct{}, max(atOnce, 1))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != PathModel {
			http.Error(w, "Only POST "+PathModel+" is served here.", http.StatusNotFound) // as the gateway says it
			return
		}
		select {
		case places <- struct{}{}:
			defer func() { <-places }()
			proxy.ServeHTTP(w, r)
		case <-r.Context().Done():
		}
	})
}

// write puts a file in place for this user alone, whatever was there before.
func write(name, text string) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return err
	}
	tmp := name + ".tmp"
	_ = os.Remove(tmp)
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}
