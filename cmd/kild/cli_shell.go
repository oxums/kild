package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/coder/websocket"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"
)

// kild shell, kild ssh and kild ssh-key: a terminal in a running service over
// the API's terminal socket (core/terminal), and helpers for the SSH gateway
// (core/sshgw). Protocol: binary frames are terminal bytes, text frames JSON
// control ({"type":"resize"|"ping"|"close"} up; session/exit/detached/error down).

type shellMsg struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Shell     string `json:"shell"`
	Offset    int64  `json:"offset"`
	Resumed   bool   `json:"resumed"`
	Truncated bool   `json:"truncated"`
	Code      *int32 `json:"code"`
	Reason    string `json:"reason"`
	ErrCode   string `json:"errorCode"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	EndsMs    int64  `json:"endsMs"` // guests (cli_termshare.go)
	WarnMs    int64  `json:"warnMs"`
}

type apiSSHKey struct {
	Type        string `json:"type"`
	Fingerprint string `json:"fingerprint"`
	Comment     string `json:"comment"`
	Line        string `json:"line"`
}

type apiSSH struct {
	Enabled     bool        `json:"enabled"`
	Listening   bool        `json:"listening"`
	Port        int         `json:"port"`
	Host        string      `json:"host"`
	Fingerprint string      `json:"fingerprint"`
	Error       string      `json:"error"`
	Command     string      `json:"command"`
	User        string      `json:"user"`
	KnownHosts  string      `json:"knownHosts"`
	Keys        []apiSSHKey `json:"keys"`
}

// askpassEnv makes this binary answer OpenSSH's password prompt with a Kild
// token (SSH_ASKPASS runs a program without arguments, so it cannot be a subcommand).
const askpassEnv = "KILD_SSH_ASKPASS_TOKEN"

func init() {
	if tok := os.Getenv(askpassEnv); tok != "" && os.Getenv("SSH_ASKPASS") != "" {
		if len(os.Args) > 1 && strings.Contains(strings.ToLower(os.Args[1]), "password") {
			fmt.Println(tok)
			os.Exit(0)
		}
		os.Exit(1) // a passphrase or host-key question: not ours to answer
	}

	var replica int
	var reconnects int
	shell := &cobra.Command{
		Use:   "shell [service]",
		Short: "Open a terminal in a running service or sandbox",
		Long: "Opens an interactive shell in the service's container, like the dashboard's Shell tab. The session survives a dropped connection: " +
			"kild reconnects and replays what you missed. Type ~. at the start of a line to disconnect.",
		Example: `  kild shell
  kild shell api --replica 1
  kild shell sandbox_01J…`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, first(args))
			if err != nil {
				return err
			}
			return exitWith(runShell(cmd.Context(), s, replica, "", reconnects))
		},
	}
	shell.Flags().IntVar(&replica, "replica", -1, "replica index (default: the first running one)")
	shell.Flags().IntVar(&reconnects, "reconnects", 10, "how many times to reconnect after the connection drops")
	addShareTerminal(shell) // cli_termshare.go
	root.AddCommand(cli(clientFlags(shell)))

	var printOnly bool
	sshCmd := &cobra.Command{
		Use:   "ssh [service] [-- ssh arguments]",
		Short: "SSH into a service through Kild's SSH gateway",
		Long: "Runs ssh against the gateway with the host key pinned. Without a registered key it logs in with your Kild token. " +
			"Everything after -- goes to ssh: port forwards, commands, -v.",
		Example: `  kild ssh api
  kild ssh api -- -L 5432:db:5432 -N       # reach the env's database on localhost:5432
  kild ssh api -- cat /app/package.json
  kild ssh db -- psql -U postgres -1 < dump.sql   # all of the file or nothing, also when the connection breaks
  kild ssh api --print                      # the command, for scp and sftp too`,
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			name, rest := "", args
			if dash := cmd.ArgsLenAtDash(); dash != 0 && len(args) > 0 {
				name = args[0]
				rest = args[1:]
				if dash < 0 {
					rest = nil
				}
			}
			s, err := resolveService(cmd, name)
			if err != nil {
				return err
			}
			return runSSH(cmd.Context(), s, rest, printOnly)
		},
	}
	sshCmd.Flags().BoolVar(&printOnly, "print", false, "print the ssh, scp and sftp commands instead of running ssh")
	root.AddCommand(cli(clientFlags(sshCmd)))

	keys := &cobra.Command{Use: "ssh-key", Short: "Manage the public keys the SSH gateway accepts for you"}
	ls := &cobra.Command{
		Use: "ls", Short: "List your SSH keys", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, info, err := sshInfo(cmd, "")
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(info.Keys)
			}
			if len(info.Keys) == 0 {
				stdout.step("ssh", gInfo, "No keys yet; ssh asks for your Kild token instead. Add this computer's with: kild save-ssh-key")
			}
			for _, k := range info.Keys {
				stdout.step("ssh", gOK, k.Fingerprint+"  "+k.Type+"  "+k.Comment)
			}
			return nil
		},
	}
	add := &cobra.Command{
		Use: "add [public-key-file]", Short: "Add a public key (default: this computer's own, as kild save-ssh-key does)", Args: cobra.MaximumNArgs(1),
		RunE: saveSSHKeyRun,
	}
	rm := &cobra.Command{
		Use: "rm <fingerprint>", Short: "Remove a key by its SHA256 fingerprint (see kild ssh-key ls)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, info, err := sshInfo(cmd, "")
			if err != nil {
				return err
			}
			var keep []string
			for _, k := range info.Keys {
				if k.Fingerprint != args[0] && strings.TrimPrefix(k.Fingerprint, "SHA256:") != args[0] {
					keep = append(keep, k.Line)
				}
			}
			if len(keep) == len(info.Keys) {
				return &cliError{What: "No key " + args[0], Why: "None of your keys has that fingerprint.", Fix: "List them:", Cmd: "kild ssh-key ls", Code: "not_found"}
			}
			var out []apiSSHKey
			if err := c.do(cmd.Context(), http.MethodPut, "/v1/me/ssh-keys", nil, map[string]string{"keys": strings.Join(keep, "\n")}, &out); err != nil {
				return err
			}
			stdout.step("ssh", gOK, "Removed "+args[0]+".")
			return nil
		},
	}
	keys.AddCommand(cli(clientFlags(ls)), cli(clientFlags(add)), cli(clientFlags(rm)))
	root.AddCommand(keys)
	root.AddCommand(cli(clientFlags(&cobra.Command{
		Use:   "save-ssh-key [public-key-file]",
		Short: "Let this computer in over SSH: registers its public key with your account",
		Long: "Finds this computer's public key (~/.ssh/id_ed25519.pub, then the other names OpenSSH uses) and adds it to the keys Kild's SSH gateway accepts for you. " +
			"Only the public half is read and sent. Without a key, it says how to make one. The same as kild ssh-key add; kild ssh-key ls and rm manage the keys.",
		Example: `  kild save-ssh-key
  kild save-ssh-key ~/.ssh/work.pub`,
		Args: cobra.MaximumNArgs(1), RunE: saveSSHKeyRun,
	})))
}

func saveSSHKeyRun(cmd *cobra.Command, args []string) error {
	line, file, err := readPublicKey(first(args))
	if err != nil {
		return err
	}
	c, info, err := sshInfo(cmd, "")
	if err != nil {
		return err
	}
	key, added, err := saveSSHKey(cmd.Context(), c, info, line)
	if err != nil {
		return err
	}
	if flagJSON {
		return printJSONValue(struct {
			apiSSHKey
			File  string `json:"file"`
			Added bool   `json:"added"`
		}{key, file, added})
	}
	if added {
		stdout.step("ssh", gOK, "Saved "+file+" ("+key.Fingerprint+"). This computer can now sign in over SSH as you.")
	} else {
		stdout.step("ssh", gInfo, file+" is already saved ("+key.Fingerprint+").")
	}
	if info.Listening {
		stdout.note("", "Try it: kild ssh <service>")
	} else {
		why := info.Error
		if why == "" {
			why = "sshgw.enabled is off."
		}
		stdout.note("", "The SSH gateway is not running yet, so nobody can connect: "+why+" An admin can turn it on with: kild config set sshgw.enabled true")
	}
	return nil
}

// saveSSHKey adds line to the account's keys, unless the same key is there: the comment does not count.
func saveSSHKey(ctx context.Context, c *apiClient, info *apiSSH, line string) (key apiSSHKey, added bool, err error) {
	pub, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return key, false, err
	}
	key = apiSSHKey{Type: pub.Type(), Fingerprint: ssh.FingerprintSHA256(pub), Comment: comment, Line: line}
	var lines []string
	for _, k := range info.Keys {
		if k.Fingerprint == key.Fingerprint {
			return k, false, nil
		}
		lines = append(lines, k.Line)
	}
	var out []apiSSHKey
	return key, true, c.do(ctx, http.MethodPut, "/v1/me/ssh-keys", nil, map[string]string{"keys": strings.Join(append(lines, line), "\n")}, &out)
}

// ---- kild shell ----

func shellURL(c *apiClient, s *service, q url.Values) string {
	u := *c.base
	u.Scheme = map[string]string{"https": "wss", "http": "ws"}[u.Scheme]
	if strings.HasPrefix(s.id, "sandbox_") { // same protocol, the sandbox's own route
		u.Path += "/v1/sandboxes/" + url.PathEscape(s.id) + "/terminal"
	} else {
		u.Path += "/v1/resources/" + url.PathEscape(s.id) + "/shell"
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// exitWith ends kild with the remote shell's status, like ssh.
func exitWith(code int32, err error) error {
	if err == nil && code != 0 {
		os.Exit(int(code))
	}
	return err
}

// runShell runs one session until the remote shell exits; it answers its exit code.
// session resumes one ("": a new one).
func runShell(ctx context.Context, s *service, replica int, session string, reconnects int) (int32, error) {
	code, err := runTerminal(ctx, s.c, session, reconnects, func(ctx context.Context, session string, offset int64, cols, rows int) (*websocket.Conn, *http.Response, error) {
		q := url.Values{"cols": {strconv.Itoa(cols)}, "rows": {strconv.Itoa(rows)}, "source": {"cli"}}
		if replica >= 0 {
			q.Set("replica", strconv.Itoa(replica))
		}
		if session != "" {
			q.Set("session", session)
			q.Set("offset", strconv.FormatInt(offset, 10))
		}
		return websocket.Dial(ctx, shellURL(s.c, s, q), &websocket.DialOptions{HTTPClient: s.c.hc,
			HTTPHeader: http.Header{"Authorization": {"Bearer " + s.c.token}, "User-Agent": {userAgent()}}})
	})
	if ce := (*cliError)(nil); errors.As(err, &ce) && ce.Code == "input_lost" {
		ce.Fix += " A command that must get all of its input or none takes it over SSH:"
		ce.Cmd = "kild ssh " + quoteArg(s.name) + " -- <command> < <file>"
	}
	return code, err
}

// runTerminal connects this terminal to a remote one, again after each drop.
func runTerminal(ctx context.Context, c *apiClient, session string, reconnects int,
	dial func(ctx context.Context, session string, offset int64, cols, rows int) (*websocket.Conn, *http.Response, error)) (int32, error) {
	in, out := os.Stdin, os.Stdout
	tty := term.IsTerminal(in.Fd()) && term.IsTerminal(out.Fd())
	scr := &modeKeeper{w: out, tty: tty}
	defer scr.restore()
	cols, rows := 80, 24
	if tty {
		if w, h, err := term.GetSize(out.Fd()); err == nil {
			cols, rows = w, h
		}
		enableVT(out)
		st, err := term.MakeRaw(in.Fd())
		if err != nil {
			return 0, &cliError{What: "Can't switch the terminal to raw mode", Why: err.Error(), Fix: "Run kild shell from an interactive terminal.", Code: "no_tty", err: err}
		}
		defer func() { _ = term.Restore(in.Fd(), st) }()
	}
	nl := map[bool]string{true: "\r\n", false: "\n"}[tty]

	// Keystrokes are read once and handed to whichever connection is live.
	keys := make(chan []byte, 16)
	var piped atomic.Bool // there is input from a pipe that may not have arrived
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				piped.Store(!term.IsTerminal(in.Fd()))
				keys <- bytes.Clone(buf[:n])
			}
			if err != nil {
				close(keys)
				return
			}
		}
	}()

	var offset int64
	resuming := session != ""
	for attempt := 0; ; attempt++ {
		if tty {
			if w, h, err := term.GetSize(out.Fd()); err == nil {
				cols, rows = w, h
			}
		}
		dctx, cancel := context.WithTimeout(ctx, c.timeout)
		conn, res, err := dial(dctx, session, offset, cols, rows)
		cancel()
		if err != nil {
			if res != nil && res.StatusCode >= 400 {
				return 0, c.problemErr(res)
			}
			if session == "" || resuming || attempt >= reconnects || ctx.Err() != nil {
				return 0, c.transportErr(err)
			}
			_, _ = fmt.Fprintf(os.Stderr, "%s[kild] connection lost; reconnecting (%d/%d)…%s", nl, attempt+1, reconnects, nl)
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(min(time.Duration(attempt+1)*time.Second, 5*time.Second)):
			}
			continue
		}
		resuming = false
		conn.SetReadLimit(4 << 20)
		code, done, err := pumpShell(ctx, conn, scr, keys, &piped, &session, &offset, cols, rows, tty, nl)
		_ = conn.CloseNow()
		if done || err != nil {
			return code, err
		}
		if piped.Load() { // what was on its way is lost, and what follows would run with a hole before it
			return 0, &cliError{What: "Lost the connection to the shell", Why: "Part of the input may not have arrived, so the rest was not sent.",
				Fix: "Look at what has run before you send the rest.", Code: "input_lost"}
		}
		if attempt >= reconnects {
			return 0, &cliError{What: "Lost the connection to the shell", Why: fmt.Sprintf("It dropped %d times.", attempt+1),
				Fix: "The shell keeps running for terminal.reconnect_grace; run kild shell again within that time to pick it up.", Code: "disconnected"}
		}
		attempt = -1 // connected fine before: start the count again
		_, _ = fmt.Fprintf(os.Stderr, "%s[kild] connection lost; reconnecting…%s", nl, nl)
	}
}

// modeKeeper is this terminal. It remembers the modes that programs over there switched ("\x1b[?1049h": the second
// screen, "\x1b[?1003h": the mouse), to put them back when the session ends under vim or htop: taken over, out of time.
type modeKeeper struct {
	w    io.Writer
	tty  bool
	mode map[string]bool
	tail []byte // may be the start of a sequence
}

var reMode = regexp.MustCompile("\x1b\\[\\?([0-9;]+)([hl])")

func (s *modeKeeper) Write(b []byte) (int, error) {
	if s.tty {
		seen := append(s.tail, b...)
		for _, m := range reMode.FindAllSubmatch(seen, -1) {
			for n := range strings.SplitSeq(string(m[1]), ";") {
				if s.mode == nil {
					s.mode = map[string]bool{"7": true, "25": true} // on in every terminal: wrapping, the cursor
				}
				s.mode[n] = m[2][0] == 'h'
			}
		}
		s.tail = nil
		if i := bytes.LastIndexByte(seen, 0x1b); i >= 0 && len(seen)-i < 64 {
			s.tail = bytes.Clone(seen[i:])
		}
	}
	return s.w.Write(b)
}

func (s *modeKeeper) restore() {
	for _, n := range slices.Sorted(maps.Keys(s.mode)) {
		if usual := n == "7" || n == "25"; s.mode[n] != usual {
			_, _ = fmt.Fprintf(s.w, "\x1b[?%s%s\x1b[0m", n, map[bool]string{true: "h", false: "l"}[usual])
		}
	}
	s.mode = nil
}

// pumpShell copies one connection. done: the session is over (exit, ended, error); otherwise reconnect.
func pumpShell(ctx context.Context, conn *websocket.Conn, out *modeKeeper, keys <-chan []byte, piped *atomic.Bool, session *string, offset *int64, cols, rows int, tty bool, nl string) (int32, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		code int32
		done bool
		err  error
	}
	res := make(chan result, 2)
	var last atomic.Int64 // the ping after the last of the input: its answer says that all of it has arrived
	go func() {
		pongs := int64(0)
		var warn *time.Timer
		defer func() {
			if warn != nil {
				warn.Stop()
			}
		}()
		for {
			typ, b, err := conn.Read(ctx)
			if err != nil {
				if ctx.Err() != nil {
					res <- result{done: true, err: ctx.Err()}
					return
				}
				var ce websocket.CloseError
				if errors.As(err, &ce) && ce.Code == websocket.StatusNormalClosure && *session == "" {
					res <- result{done: true}
					return
				}
				res <- result{}
				return
			}
			if typ == websocket.MessageBinary {
				_, _ = out.Write(b)
				*offset += int64(len(b))
				continue
			}
			var m shellMsg
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			m.Title, m.Detail = plainText(m.Title), plainText(m.Detail) // names of people and services are in them
			switch m.Type {
			case "pong":
				if pongs++; pongs == last.Load() {
					piped.Store(false)
				}
			case "session":
				if m.ID == "" {
					m.ID = "guest" // a guest's token names the session, not an id
				}
				*session, *offset = m.ID, m.Offset
				if m.EndsMs > 0 && m.WarnMs > 0 && warn == nil {
					ends := time.UnixMilli(m.EndsMs)
					warn = time.AfterFunc(time.Until(ends)-time.Duration(m.WarnMs)*time.Millisecond, func() { // at once when it is shorter than that
						_, _ = fmt.Fprintf(os.Stderr, "%s[kild] this session ends in %s, and the shell with it: save your work%s", nl, shortFor(time.Until(ends)), nl)
					})
				}
				if m.Truncated {
					_, _ = fmt.Fprintf(os.Stderr, "[kild] older output was dropped while you were away%s", nl)
				}
			case "exit":
				out.restore() // before the words below: they would go with the second screen
				code := int32(0)
				if m.Code != nil {
					code = *m.Code
				}
				if m.Title != "" { // a guest is told in words
					_, _ = fmt.Fprintf(os.Stderr, "%s[kild] %s. %s%s", nl, m.Title, m.Detail, nl)
				} else if code < 0 || (m.Reason != "" && m.Reason != "exited") {
					_, _ = fmt.Fprintf(os.Stderr, "%s[kild] the shell ended: %s%s", nl, m.Reason, nl)
				}
				if code < 0 {
					code = 1 // ended without an exit status
				}
				res <- result{code: code, done: true}
				return
			case "detached":
				e := &cliError{What: "Session taken over", Why: m.Reason, Code: "detached"}
				if m.Title != "" {
					e.What, e.Why = m.Title, m.Detail
				}
				res <- result{done: true, err: e}
				return
			case "error":
				res <- result{done: true, err: &cliError{What: m.Title, Why: m.Detail, Code: m.ErrCode}}
				return
			}
		}
	}()
	go func() {
		atLineStart, tilde := true, false
		resize := time.NewTicker(500 * time.Millisecond) // shortcut: polls the size (no SIGWINCH on Windows), fine for a human resizing
		defer resize.Stop()
		ping := time.NewTicker(pingEvery()) // proxies drop a quiet connection: nginx after 60 s, Cloudflare after 100
		defer ping.Stop()
		pings := int64(0)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ping.C:
				pings++
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`))
			case <-resize.C:
				if !tty {
					continue
				}
				if w, h, err := term.GetSize(os.Stdout.Fd()); err == nil && (w != cols || h != rows) {
					cols, rows = w, h
					b, _ := json.Marshal(map[string]any{"type": "resize", "cols": w, "rows": h})
					_ = conn.Write(ctx, websocket.MessageText, b)
				}
			case k, ok := <-keys:
				if !ok { // stdin ended (a pipe): stop sending and let the remote shell finish, as ssh does
					keys = nil
					pings++
					last.Store(pings)
					_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`))
					continue
				}
				// ~. at the start of a line disconnects, as in ssh.
				data := make([]byte, 0, len(k)+1)
				for _, c := range k {
					switch {
					case tilde:
						tilde = false
						if c == '.' {
							_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"close"}`))
							res <- result{done: true}
							return
						}
						data = append(data, '~')
					case atLineStart && c == '~':
						tilde = true
						continue
					}
					data = append(data, c)
					atLineStart = c == '\r' || c == '\n'
				}
				if len(data) == 0 {
					continue
				}
				if err := conn.Write(ctx, websocket.MessageBinary, data); err != nil {
					return
				}
			}
		}
	}()
	r := <-res
	return r.code, r.done, r.err
}

func pingEvery() time.Duration {
	d, err := time.ParseDuration(cliSetting("cli.terminal.ping_interval", "25s"))
	if err != nil {
		return 25 * time.Second
	}
	if d <= 0 {
		return math.MaxInt64 // 0: never
	}
	return d
}

// ---- kild ssh ----

func sshInfo(cmd *cobra.Command, resID string) (*apiClient, *apiSSH, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, nil, err
	}
	q := url.Values{}
	if resID != "" {
		q.Set("resourceId", resID)
	}
	var info apiSSH
	if err := c.do(cmd.Context(), http.MethodGet, "/v1/ssh", q, nil, &info); err != nil {
		return nil, nil, err
	}
	return c, &info, nil
}

func runSSH(ctx context.Context, s *service, extra []string, printOnly bool) error {
	var info apiSSH
	if err := s.c.do(ctx, http.MethodGet, "/v1/ssh", url.Values{"resourceId": {s.id}}, nil, &info); err != nil {
		return err
	}
	if !info.Listening {
		why := info.Error
		if why == "" {
			why = "sshgw.enabled is off."
		}
		return &cliError{What: "The SSH gateway is not running", Why: why, Fix: "An admin can turn it on and pick the port:", Cmd: "kild config set sshgw.enabled true\nkild config set sshgw.listen :2222", Code: "ssh_off"}
	}
	host := strings.TrimSuffix(strings.SplitN(info.KnownHosts, " ", 2)[0], "]")
	host = strings.TrimPrefix(strings.Split(host, "]:")[0], "[")
	if printOnly {
		if flagJSON {
			return printJSONValue(info)
		}
		stdout.step("ssh", gInfo, info.Command)
		stdout.step("scp", gInfo, fmt.Sprintf("scp -P %d ./file %s@%s:/app/", info.Port, info.User, host))
		stdout.step("sftp", gInfo, fmt.Sprintf("sftp -P %d %s@%s", info.Port, info.User, host))
		stdout.note("", "Host key "+info.Fingerprint+". Add it to known_hosts: "+info.KnownHosts)
		return nil
	}
	bin, err := exec.LookPath("ssh")
	if err != nil {
		return &cliError{What: "ssh is not installed", Why: "kild ssh runs your OpenSSH client.",
			Fix:  "Install it (Debian/Ubuntu: apt install openssh-client; Windows: Settings → Apps → Optional features → OpenSSH Client), or use the web terminal: kild shell " + s.name,
			Code: "no_ssh"}
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.TempDir()
	}
	kh := filepath.Join(dir, "kild", "known_hosts")
	if err := os.MkdirAll(filepath.Dir(kh), 0o700); err == nil {
		_ = os.WriteFile(kh, []byte(info.KnownHosts+"\n"), 0o600)
	}
	args := []string{"-o", "UserKnownHostsFile=" + kh, "-o", "StrictHostKeyChecking=yes", "-p", strconv.Itoa(info.Port), info.User + "@" + host}
	c := exec.CommandContext(ctx, bin, append(args, extra...)...) //nolint:gosec // the user's own ssh with the user's own arguments
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.Env = os.Environ()
	if len(info.Keys) == 0 && s.c.token != "" {
		self, err := os.Executable()
		if err == nil {
			c.Env = append(c.Env, "SSH_ASKPASS="+self, "SSH_ASKPASS_REQUIRE=force", askpassEnv+"="+s.c.token)
		}
	}
	if err := c.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.ExitCode()) // ssh already said what went wrong
		}
		return err
	}
	return nil
}

// sshKeyNames are the keys OpenSSH tries by itself, the best first.
var sshKeyNames = []string{"id_ed25519", "id_ed25519_sk", "id_ecdsa", "id_ecdsa_sk", "id_rsa"}

// readPublicKey returns the key in file, or this computer's own, as one authorized_keys line.
func readPublicKey(file string) (line, path string, err error) {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".ssh")
	cands := []string{file}
	if file == "" {
		cands = nil
		for _, n := range sshKeyNames {
			cands = append(cands, filepath.Join(dir, n+".pub"))
		}
	}
	for _, f := range cands {
		b, err := os.ReadFile(f) //nolint:gosec // the user's own key file
		if errors.Is(err, os.ErrNotExist) && file == "" {
			continue
		}
		if err != nil {
			return "", "", &cliError{What: "Can't read " + f, Why: err.Error(), Fix: "Check the path and that you may read it.", Code: "not_found", err: err}
		}
		if strings.Contains(string(b), "PRIVATE KEY") {
			return "", "", &cliError{What: f + " is a private key", Why: "Only the public half goes to the server.", Fix: "Pass the .pub file next to it:", Cmd: "kild save-ssh-key \"" + f + ".pub\"", Code: "private_key"}
		}
		pub, comment, _, _, err := ssh.ParseAuthorizedKey(b)
		if err != nil {
			return "", "", &cliError{What: f + " holds no public key", Why: "It should be one line that begins with ssh-ed25519, ecdsa-sha2 or ssh-rsa.",
				Fix: "Pass the .pub file that ssh-keygen wrote. If that is this one, write it again from the private key:", Cmd: writePublicHalf(strings.TrimSuffix(f, ".pub")), Code: "invalid_key", err: err}
		}
		return strings.TrimSpace(strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + " " + comment), f, nil
	}
	const again = "\nkild save-ssh-key"
	for _, n := range sshKeyNames { // making a new one would offer to overwrite it
		f := filepath.Join(dir, n)
		if _, err := os.Stat(f); err == nil {
			return "", "", &cliError{What: "The public half of your SSH key is missing", Why: f + " is there, and " + n + ".pub is not.", Fix: "Write it again from the private key (it changes nothing else), then save it:",
				Cmd: writePublicHalf(f) + again, Code: "no_public_key"}
		}
	}
	e := &cliError{What: "This computer has no SSH key yet", Why: "There is none of " + strings.Join(sshKeyNames, ", ") + " in " + dir + ".",
		Fix: "Make one (press Enter to accept the file name; a passphrase is optional), then save it:", Cmd: "ssh-keygen -t ed25519" + again, Code: "no_key"}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		e.Why += " ssh-keygen, which makes one, is not installed either."
		e.Fix = "Install OpenSSH first (" + installOpenSSH[runtime.GOOS] + "), then make a key and save it:"
	}
	return "", "", e
}

// writePublicHalf is the command that writes key's .pub file. In Windows PowerShell > writes UTF-16, which OpenSSH cannot read.
func writePublicHalf(key string) string {
	if runtime.GOOS == "windows" {
		return "ssh-keygen -y -f \"" + key + "\" | Set-Content -Encoding ascii \"" + key + ".pub\""
	}
	return "ssh-keygen -y -f \"" + key + "\" > \"" + key + ".pub\""
}

var installOpenSSH = map[string]string{
	"windows": "Settings → System → Optional features → OpenSSH Client",
	"darwin":  "it comes with macOS: xcode-select --install",
	"linux":   "Debian and Ubuntu: sudo apt install openssh-client; Fedora: sudo dnf install openssh-clients; Alpine: apk add openssh-keygen; Arch: sudo pacman -S openssh",
}
