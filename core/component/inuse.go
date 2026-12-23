package component

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// ErrInUse: an instance was not deleted because something still runs on it, or may.
var ErrInUse = errors.New("still in use")

// The key says agent, as the kild agent had this check first.
var setDeleteWait = config.NewDuration("agent.component.delete_wait", 10*time.Second, config.UnitOf("ms"), config.Range(0, 600_000), config.IsAdvanced(),
	config.Desc("Wait before a backend is deleted", "How long Kild waits for a container backend to say what still runs on it, before it deletes one that does not answer."))

// Unused refuses (ErrInUse) to delete a container backend that still has
// workloads: its files go with it, and nothing could stop or show those
// workloads afterwards. One that does not answer for agent.component.delete_wait
// can be deleted, or it could never be got rid of. Ask it before Delete.
func (h *Host) Unused(ctx context.Context, s Snapshot) error {
	if !strings.HasPrefix(s.Component, "c/") {
		return nil
	}
	if !s.Enabled { // workloads outlive their backend, and it takes no calls to say which
		return fmt.Errorf("%w, or it may be: %q is turned off, so Kild cannot see what runs on it, and what was started there goes on without it. Turn %q on in Settings → Components, then delete it again. If it does not answer then, it can be deleted all the same",
			ErrInUse, s.Name, s.Name)
	}
	conn, err := h.Conn(s.ID)
	if err != nil {
		return nil //nolint:nilerr // see above
	}
	wait, cancel := context.WithTimeout(ctx, setDeleteWait.Get(h.cfg, config.Instance))
	defer cancel()
	client := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
	res, err := client.List(wait, connect.NewRequest(&containerv1.ListRequest{}))
	for ; err != nil && wait.Err() == nil; res, err = client.List(wait, connect.NewRequest(&containerv1.ListRequest{})) {
		select { // containerd or Docker restarts, for one
		case <-wait.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	if err := ctx.Err(); err != nil {
		return err // the caller gave up, which is no answer
	}
	if err != nil {
		return nil //nolint:nilerr // see above
	}
	dir, err := h.stateDir(s.ID)
	if err != nil {
		return err
	}
	n, shared := 0, h.sharesWorkloads(ctx, s)
	for _, w := range res.Msg.GetWorkloads() {
		if shared { // the list has the other instance's too: a workload's logs are with the one that runs it
			if _, err := os.Stat(filepath.Join(dir, "logs", w.Handle)); errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}
		n++
	}
	if n == 0 {
		return nil
	}
	some := map[bool]string{true: "one service, job or sandbox", false: fmt.Sprintf("%d services, jobs or sandboxes", n)}[n == 1]
	return fmt.Errorf("%w: %q has %s, and nothing could stop them once it is gone. For each service, choose another Container backend in its Settings, Deploy, and deploy it. Delete the sandboxes. Then delete %q again",
		ErrInUse, s.Name, some, s.Name)
}

// sharesWorkloads: another instance of the same component uses the same
// containerd namespace, so each of the two lists the other's workloads as well.
// One without a namespace (c/docker) lists only its own: it marks each container with its instance.
func (h *Host) sharesWorkloads(ctx context.Context, s Snapshot) bool {
	place := func(id string) (p struct {
		Namespace         string `json:"namespace"`
		ContainerdAddress string `json:"containerdAddress"`
	}, ok bool,
	) {
		rc, err := h.Config(ctx, id)
		return p, err == nil && json.Unmarshal(rc.Config, &p) == nil
	}
	own, ok := place(s.ID)
	return ok && own.Namespace != "" && slices.ContainsFunc(h.List(), func(o Snapshot) bool {
		if o.ID == s.ID || o.Component != s.Component {
			return false
		}
		p, ok := place(o.ID)
		return ok && p == own
	})
}
