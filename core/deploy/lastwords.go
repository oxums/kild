package deploy

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// A replica that dies while starting is usually gone before the log
// collector's next discovery pass, and the deploy deletes it right after:
// its output would be lost. The deploy copies its last lines into the
// deploy logs and quotes the end of them in the crash message.

var (
	setCrashTail = config.NewInt("deploy.crash.tail_lines", 30,
		config.Desc("Output kept from a replica that dies while starting", "How many of its last output lines (stdout and stderr) are copied into the deploy logs when a replica exits before it is ready. 0: none."),
		config.Range(0, 2000), scoped)
	setCrashQuote = config.NewInt("deploy.crash.message_chars", 240,
		config.Desc("Output quoted in a crash message", "How many characters of a replica's last output the deployment's crash message quotes. 0: none."),
		config.Range(0, 4000), scoped)
	setCrashTailTimeout = config.NewDuration("deploy.crash.tail_timeout", 3*time.Second,
		config.Desc("Reading a crashed replica's output", "How long the deploy waits for the container backend to return a crashed replica's last lines."),
		config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced())
)

// crashOutputLines is how much of it Options.CrashOutput gets: a stack trace is
// often longer than what the deploy logs show.
const crashOutputLines = 500

type logsClient interface {
	Logs(context.Context, *connect.Request[containerv1.LogsRequest]) (*connect.ServerStreamForClient[containerv1.LogsResponse], error)
}

// outputTail reads the last n lines a workload wrote to stdout and stderr (best effort).
func (e *Engine) outputTail(ctx context.Context, c logsClient, handle string, n int) []string {
	ctx, cancel := context.WithTimeout(ctx, setCrashTailTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	// Ask for more than n: the backend's own lines (pulled, started, exited) count against the tail.
	st, err := c.Logs(ctx, connect.NewRequest(&containerv1.LogsRequest{Handle: handle, TailLines: uint32(n + 16)})) //nolint:gosec // n is range-checked
	if err != nil {
		return nil
	}
	defer func() { _ = st.Close() }()
	var out []string
	for st.Receive() {
		for _, l := range st.Msg().Entries {
			if l.Stream == containerv1.LogStream_LOG_STREAM_SYSTEM {
				continue
			}
			if t := strings.TrimRight(l.Text, "\r\n"); strings.TrimSpace(t) != "" {
				out = append(out, t)
			}
		}
	}
	return out[max(0, len(out)-n):]
}

// lastWords copies a replica that exited while starting into the deploy logs
// and returns a sentence quoting the end of its output ("" when it printed
// nothing or quoting is off).
func (e *Engine) lastWords(ctx context.Context, c logsClient, d *domain.Deployment, snap *Snapshot, w *containerv1.Workload) string {
	chain := e.chain(snap.ProjectID, d.EnvironmentID)
	n := setCrashTail.Get(e.cfg, chain)
	if n <= 0 && e.crashOutput == nil {
		return ""
	}
	read := n
	if e.crashOutput != nil {
		read = max(n, crashOutputLines)
	}
	lines := e.outputTail(ctx, c, w.Handle, read)
	if e.crashOutput != nil && len(lines) > 0 {
		e.crashOutput(d.ResourceID, d.ID, w.Spec.GetLabels()[LabelReplica], lines)
	}
	if n <= 0 {
		return ""
	}
	lines = lines[max(0, len(lines)-n):]
	who := lowerFirst(replicaName(w))
	if len(lines) == 0 {
		e.logs(d.ResourceID, d.ID, "system", fmt.Sprintf("%s printed nothing before it exited with code %d.", replicaName(w), w.ExitCode))
		return ""
	}
	out := make([]string, 0, len(lines)+1)
	out = append(out, fmt.Sprintf("What %s printed before it exited with code %d:", who, w.ExitCode))
	for _, l := range lines {
		out = append(out, "  "+l) // indented: an app's own [kild:…] marker stays plain text
	}
	e.logs(d.ResourceID, d.ID, "system", out...)
	q := quoteTail(lines, setCrashQuote.Get(e.cfg, chain))
	if q == "" {
		return ""
	}
	if e.redact != nil {
		q = e.redact(d.ResourceID, q)
	}
	return " Its last output: “" + q + "”."
}

// quoteTail is the end of lines in at most limit characters, joined with " ⏎ ".
func quoteTail(lines []string, limit int) string {
	if limit <= 0 {
		return ""
	}
	var parts []string
	size := 0
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if size+len([]rune(l)) > limit {
			if len(parts) == 0 { // one long line: keep its end, where errors usually are
				r := []rune(l)
				parts = append(parts, "…"+string(r[len(r)-limit:]))
			}
			break
		}
		parts = append([]string{l}, parts...)
		size += len([]rune(l)) + 3
	}
	return strings.Join(parts, " ⏎ ")
}
