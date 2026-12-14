package api

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/store"
)

// Live reload of file mounts (P2b, runops; deploy/sharedfiles.go): what a
// file mount does when its content changes.

// reloadSignals are the signals a reload may send (the ones servers reload on).
var reloadSignals = []string{"SIGHUP", "SIGUSR1", "SIGUSR2", "SIGWINCH", "SIGQUIT", "SIGINT", "SIGTERM"}

// reloadOf validates a file mount's onChange settings.
func reloadOf(in FileMountInput, path string) (onChange, signal, command string, err error) {
	switch in.OnChange {
	case "", "redeploy":
		return "", "", "", nil
	case "signal":
		sig := strings.ToUpper(strings.TrimSpace(in.ReloadSignal))
		if sig != "" && !strings.HasPrefix(sig, "SIG") {
			sig = "SIG" + sig
		}
		if sig != "" && !slices.Contains(reloadSignals, sig) {
			return "", "", "", fmt.Errorf("%w: %s: reload signal %q: use one of %s (empty: deploy.files.reload_signal, SIGHUP)", store.ErrInvalid, path, in.ReloadSignal, strings.Join(reloadSignals, ", "))
		}
		return "signal", sig, "", nil
	case "command":
		cmd := strings.TrimSpace(in.ReloadCommand)
		if cmd == "" {
			return "", "", "", fmt.Errorf("%w: %s: reload on change with a command needs reloadCommand, e.g. nginx -s reload", store.ErrInvalid, path)
		}
		if len(cmd) > 1000 {
			return "", "", "", fmt.Errorf("%w: %s: the reload command is longer than 1000 characters; put it in a script in the image", store.ErrInvalid, path)
		}
		return "command", "", cmd, nil
	}
	return "", "", "", fmt.Errorf("%w: %s: onChange %q: use redeploy, signal or command", store.ErrInvalid, path, in.OnChange)
}
