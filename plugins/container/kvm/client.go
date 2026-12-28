package kvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/plugins/container/vmnet"
	"github.com/lu2000luk/kild/plugins/hostreq"
)

// sockets are the places where Incus listens, tried in this order.
var sockets = []string{"/run/incus/unix.socket", "/var/lib/incus/unix.socket"}

// client speaks Incus' REST API over its unix socket.
type client struct {
	where   string // for messages
	project string
	timeout time.Duration // of a call that answers at once
	http    *http.Client
}

type dialFunc func(ctx context.Context, socket string) (net.Conn, error)

func dialUnix(ctx context.Context, socket string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", socket)
}

func newClient(c *Config, dial dialFunc) *client {
	try := sockets
	if c.Socket != "" {
		try = []string{c.Socket}
	}
	return &client{where: strings.Join(try, " or "), project: c.Project, timeout: secs(c.RequestTimeout), http: &http.Client{Transport: &http.Transport{
		IdleConnTimeout: time.Minute,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var found error
			for _, s := range try {
				conn, err := dial(ctx, s)
				if err == nil {
					return conn, nil
				}
				if found == nil || errors.Is(found, fs.ErrNotExist) {
					found = err
				}
			}
			return nil, found
		},
	}}}
}

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

// url makes an address from path segments; each is escaped, so a name cannot
// become another call. Everything about instances is asked in Kild's project.
func (c *client) url(q url.Values, segments ...string) string {
	var b strings.Builder
	b.WriteString("http://incus/1.0")
	for _, s := range segments {
		b.WriteString("/" + url.PathEscape(s))
	}
	if len(segments) > 0 && (segments[0] == "instances" || segments[0] == "operations" || segments[0] == "events") {
		if q == nil {
			q = url.Values{}
		}
		q.Set("project", c.project)
	}
	if len(q) > 0 {
		b.WriteString("?" + q.Encode())
	}
	return b.String()
}

// reply is what Incus wraps every answer in.
type reply struct {
	Type      string          `json:"type"` // sync, async, error
	ErrorCode int             `json:"error_code"`
	Error     string          `json:"error"`
	Metadata  json.RawMessage `json:"metadata"`
}

// operation is work that Incus does after it answered.
type operation struct {
	ID         string              `json:"id"`
	CreatedAt  time.Time           `json:"created_at"`
	StatusCode int                 `json:"status_code"`
	Resources  map[string][]string `json:"resources"`
	Metadata   map[string]any      `json:"metadata"`
	Err        string              `json:"err"`
	Desc       string              `json:"description"`
}

const (
	opOK     = 200
	opFailed = 400 // and above
)

// apiError is a refusal of Incus.
type apiError struct {
	Code int
	Msg  string
}

func (e *apiError) Error() string { return e.Msg }

func isCode(err error, code int) bool {
	var a *apiError
	return errors.As(err, &a) && a.Code == code
}

// downError: Incus was not reached, so nothing is known about its machines.
type downError struct {
	where string
	err   error
}

func (e *downError) Unwrap() error { return e.err }
func (e *downError) Error() string {
	var u *url.Error
	var busy *apiError
	err := e.err
	if errors.As(err, &busy) {
		return fmt.Sprintf("Incus is starting or stopping right now (%s). Kild asks again by itself, or try again in a moment. If this stays, `sudo journalctl -u incus -n 50` says why", busy.Msg)
	}
	if errors.As(err, &u) {
		err = u.Err
	}
	fix := "Look at it with `sudo systemctl status incus`, and start it with `sudo systemctl start incus`"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		fix = "It takes connections and gives no answer, so it hangs. See why with `sudo journalctl -u incus -n 50`, and start it anew with `sudo systemctl restart incus`"
	case errors.Is(err, fs.ErrPermission):
		fix = "Kild's agent has to run as root, as its service does (systemctl cat kild-agent)"
	case errors.Is(err, fs.ErrNotExist):
		fix = "If it is installed, start it with `sudo systemctl start incus`. If it listens somewhere else, set the socket in " + settingsAt + ". " + hostreq.Incus.Fix()
	}
	return fmt.Sprintf("Incus does not answer on %s (%v). Machines that run go on running meanwhile. %s", e.where, err, fix)
}

func isDown(err error) bool {
	var d *downError
	return errors.As(err, &d)
}

// send makes a request and answers its response, or Incus' error.
func (c *client) send(ctx context.Context, method, address string, body io.Reader, header map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := c.http.Do(req)
	if err != nil {
		if context.Cause(ctx) != nil && errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, &downError{c.where, err}
	}
	if res.StatusCode < 400 {
		return res, nil
	}
	defer func() { _ = res.Body.Close() }()
	return nil, c.refusal(res)
}

// refusal is Incus' reason for not doing what it was asked.
func (c *client) refusal(res *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var r reply
	if json.Unmarshal(b, &r) != nil || r.Error == "" {
		r.Error = vmnet.Printable(string(b), 300)
	}
	refused := &apiError{res.StatusCode, vmnet.Printable(r.Error, 2000)}
	if refused.Code == http.StatusServiceUnavailable && busyPattern.MatchString(refused.Msg) {
		return &downError{c.where, refused}
	}
	return refused
}

// busyPattern is how Incus answers everything until it has started, which takes
// a while after the server's own start, and what it takes no more while it
// stops. A 503 with another text is a real refusal: a storage pool is away.
var busyPattern = regexp.MustCompile(`(?i)starting up|shutting down`)

// call makes a request with a JSON body. out gets the answer's metadata; an
// answer that is an operation is returned instead.
func (c *client) call(ctx context.Context, method, address string, body, out any) (*operation, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.callFor(ctx, method, address, body, out)
}

func (c *client) callFor(ctx context.Context, method, address string, body, out any) (*operation, error) {
	var in io.Reader
	header := map[string]string{}
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		in, header["Content-Type"] = bytes.NewReader(b), "application/json"
	}
	res, err := c.send(ctx, method, address, in, header)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var r reply
	if err := json.NewDecoder(res.Body).Decode(&r); err != nil {
		return nil, &downError{c.where, fmt.Errorf("its answer broke off: %w", err)}
	}
	if r.Type == "error" {
		return nil, &apiError{r.ErrorCode, vmnet.Printable(r.Error, 2000)}
	}
	if r.Type == "async" {
		var op operation
		if err := json.Unmarshal(r.Metadata, &op); err != nil || op.ID == "" {
			return nil, fmt.Errorf("incus answered an operation that Kild cannot read: %w", errors.Join(err, errors.New("it has no id")))
		}
		return &op, nil
	}
	if out != nil {
		if err := json.Unmarshal(r.Metadata, out); err != nil {
			return nil, fmt.Errorf("incus gave an answer that Kild cannot read: %w", err)
		}
	}
	return nil, nil
}

// errGone: Incus does not know the operation (any more). It keeps a finished
// one for five seconds, and none over a restart.
var errGone = errors.New("Incus was restarted while it worked on this. Try again") //nolint:staticcheck // a name

// waitSlice is how long one request waits for an operation, in seconds.
const waitSlice = 20

// wait returns when the operation has ended; its failure is an *apiError. With
// progress it is asked every second, and progress sees each answer.
func (c *client) wait(ctx context.Context, id string, progress func(*operation)) (*operation, error) {
	slice := waitSlice
	if progress != nil {
		slice = 1
	}
	var downSince time.Time
	for {
		var op operation
		one, cancel := context.WithTimeout(ctx, c.timeout+time.Duration(slice)*time.Second)
		_, err := c.callFor(one, http.MethodGet, c.url(url.Values{"timeout": {strconv.Itoa(slice)}}, "operations", id, "wait"), nil, &op)
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case isDown(err): // it goes on in Incus, or a restart ended it: both can be asked in a moment
			if downSince.IsZero() {
				downSince = time.Now()
			} else if time.Since(downSince) > c.timeout {
				return nil, err
			}
			if !sleep(ctx, 500*time.Millisecond) {
				return nil, ctx.Err()
			}
			continue
		case isCode(err, http.StatusNotFound):
			return nil, errGone
		case err != nil:
			return nil, err
		}
		downSince = time.Time{}
		switch {
		case op.StatusCode == opOK:
			return &op, nil
		case op.StatusCode >= opFailed:
			msg := op.Err
			if msg == "" {
				msg = "it was cancelled"
			}
			return &op, &apiError{op.StatusCode, vmnet.Printable(msg, 2000)}
		}
		if progress != nil {
			progress(&op)
		}
	}
}

// run makes a request and waits for the operation it starts.
func (c *client) run(ctx context.Context, method, address string, body any) error {
	op, err := c.call(ctx, method, address, body, nil)
	if err != nil || op == nil {
		return err
	}
	_, err = c.wait(ctx, op.ID, nil)
	return err
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// socket opens a websocket: the events, or one of an operation's.
func (c *client) socket(ctx context.Context, address string) (*websocket.Conn, error) {
	dial, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	conn, res, err := websocket.Dial(dial, "ws"+strings.TrimPrefix(address, "http"), &websocket.DialOptions{HTTPClient: c.http})
	if err != nil {
		if res == nil || res.Body == nil {
			return nil, &downError{c.where, err}
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode >= 400 { // it answers, and does not want to
			return nil, c.refusal(res)
		}
		return nil, &downError{c.where, err}
	}
	conn.SetReadLimit(-1)
	return conn, nil
}

// fds are the secrets of an exec's or a console's websockets.
func (op *operation) fds() map[string]string {
	out := map[string]string{}
	m, _ := op.Metadata["fds"].(map[string]any)
	for k, v := range m {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

func (c *client) opSocket(ctx context.Context, op *operation, fd string) (*websocket.Conn, error) {
	secret := op.fds()[fd]
	if secret == "" {
		return nil, fmt.Errorf("incus gave no connection %q", fd)
	}
	return c.socket(ctx, c.url(url.Values{"secret": {secret}}, "operations", op.ID, "websocket"))
}

// ---- what a person reads ----

// known are refusals of Incus that have a fix, by a part of their text.
var known = []struct {
	has  []string // any of these, in lower case
	code connect.Code
	say  string // %s: Incus' own words
}{
	{[]string{"no space left", "not enough space", "out of space", "insufficient free space", "quota exceeded", "insufficient data space"}, connect.CodeResourceExhausted,
		"Incus' storage is full (%s). Free space on it, or make it larger: `sudo incus storage list` shows the pools, `sudo incus storage info <pool>` what is left. " + guide + "#troubleshooting"},
	{[]string{"executable file not found", "cannot exec"}, connect.CodeFailedPrecondition,
		"Incus misses a program on this server (%s). Install the one it names with the system's package manager, then try again. Backups of machines need zstd: sudo apt-get install -y zstd"},
	{[]string{"error starting unpack", "backup file info", "backup is missing", "backup file is missing", "unsupported compression"}, connect.CodeDataLoss,
		"The machine in this backup cannot be unpacked, because the backup is cut off or damaged. Nothing of it was kept, and no other machine was touched. Restore an earlier backup. Incus said: %s"},
	{[]string{"vhost_vsock"}, connect.CodeFailedPrecondition,
		"Incus cannot run virtual machines yet: the kernel's module vhost_vsock is not loaded (%s). Load it now and at every start, and have Incus look again: " +
			"sudo modprobe vhost_vsock && echo vhost_vsock | sudo tee /etc/modules-load.d/vhost_vsock.conf && sudo systemctl restart incus"},
	{[]string{"/dev/kvm", "kvm support is missing"}, connect.CodeFailedPrecondition,
		"This server cannot run virtual machines yet: KVM is missing (%s). " + kvmFix + " Then have Incus look again: sudo systemctl restart incus"},
	{[]string{"qemu command not available", "qemu isn't", "ovmf", "edk2", "uefi firmware"}, connect.CodeFailedPrecondition,
		"Incus misses a part that virtual machines need (%s). Zabbly's packages have all of them; with others, install QEMU and its UEFI firmware (Debian and Ubuntu: sudo apt-get install -y qemu-system ovmf). Then: sudo systemctl restart incus"},
	{[]string{"is not supported on this server"}, connect.CodeFailedPrecondition,
		"Incus runs no virtual machines on this server (%s). After fixing that, have it look again: sudo systemctl restart incus. What a machine needs: " + guide + "#what-the-machine-needs"},
	{[]string{"spice is not supported"}, connect.CodeFailedPrecondition,
		"This server's QEMU was built without SPICE, which shows a machine's screen (%s). Zabbly's packages have it; with others, install QEMU's SPICE modules (Debian and Ubuntu: sudo apt-get install -y qemu-system-modules-spice). Then sudo systemctl restart incus, and restart the machine. Its console works without it"},
	{[]string{"cannot allocate memory", "cannot set up guest memory"}, connect.CodeResourceExhausted,
		"This server has too little free memory for the machine (%s). Give the machine less, stop something else, or add memory: `free -h` shows what is left"},
	{[]string{"storage pool not found"}, connect.CodeFailedPrecondition,
		"Incus has no storage pool of that name (%s). `sudo incus storage list` shows them; set the one to use in " + settingsAt + ", or make one with `sudo incus admin init --minimal`"},
	{[]string{"volatile."}, connect.CodeFailedPrecondition, "This version of Incus cannot put a machine back from a backup (%s). " + importFix},
	{[]string{"isn't allowed in this project", "is not allowed in this project", "restricted.images.servers"}, connect.CodeFailedPrecondition,
		"Incus does not let Kild's project use this image server (%s). Kild sets that when the component starts: restart it in " + settingsAt},
	{[]string{"failed getting image", "failed getting remote", "failed to fetch", "no such host", "dial tcp", "tls handshake", "i/o timeout", "image not found", "couldn't find alias", "requested image"}, connect.CodeFailedPrecondition,
		"Incus could not get the system's image from the image server (%s). Is this server online, and does its firewall let it out? The address is in " + settingsAt + ". Then deploy again"},
	{[]string{"subsequent snapshot", "subsequent internal snapshot"}, connect.CodeFailedPrecondition,
		"This storage can only go back to the newest snapshot (%s). Delete the newer ones first. " + guide + "#snapshots"},
}

const (
	kvmFix    = "Virtualization has to be on in the machine's firmware; on a cloud server the provider has to allow VMs inside VMs (nested virtualization)."
	importFix = "Incus 7.0.2 (long-term support) and 7.6 and newer can. The machine is not changed, and the backup stays as it is. Update Incus, then restore again"
)

// answer is err as this component answers it: every refusal of Incus with what to do.
func answer(err error) error {
	var c *connect.Error
	var a *apiError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &c):
		return err
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded) && !isDown(err):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	case isDown(err) || errors.Is(err, errGone):
		return connect.NewError(connect.CodeUnavailable, err)
	case !errors.As(err, &a):
		return connect.NewError(connect.CodeInternal, err)
	}
	low := strings.ToLower(a.Msg)
	for _, k := range known {
		for _, h := range k.has {
			if strings.Contains(low, h) {
				return connect.NewError(k.code, fmt.Errorf(k.say, a.Msg)) //nolint:govet // the formats are above
			}
		}
	}
	if a.Code == http.StatusNotFound {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("incus does not have it any more (%s)", a.Msg))
	}
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("incus refused: %s. `sudo journalctl -u incus -n 50` says more", a.Msg))
}

// text is what answer says, for a message in place of an error.
func text(err error) string {
	var c *connect.Error
	if errors.As(answer(err), &c) {
		return c.Message()
	}
	return err.Error()
}
