package terminal

import (
	"context"
	"time"
)

// idVar is how hangUp finds a terminal's program in its container.
const idVar = "KILD_TERMINAL_ID"

// hangUpScript ends the program that was started with the id $1 as closing a terminal does:
// SIGHUP (a shell saves its history and tells its jobs), and SIGKILL if it is still there a second
// later. The system tells what runs in the foreground. Everything it started has the id too, so
// only a process whose parent is outside the container counts: what somebody put under nohup,
// setsid or tmux lives on, as it does on every terminal.
const hangUpScript = `for sig in HUP KILL; do
	found=
	for p in /proc/[0-9]*; do
		read -r s <"$p/stat" || continue
		case "${s##*) }" in ?" 0 "*) ;; *) continue ;; esac
		case "$(cat "$p/environ")" in *"` + idVar + `=$1"*) kill -$sig "${p#/proc/}" && found=1 ;; esac
	done
	[ "$found" ] && [ $sig = HUP ] || exit 0
	sleep 1
done`

// hangUp ends a terminal's program after Kild left it. Not every backend does that by itself:
// Docker, Podman and Kubernetes let it run on in the container (moby issue 9098).
// shortcut: tried once, so after a crash of Kild, or on a machine that is out of reach just then, it
// runs on until its container restarts; keep the ids and look again at the start when that hurts.
func hangUp(ctx context.Context, wl *Workload, id string) {
	_, _ = runSh(context.WithoutCancel(ctx), wl, 10*time.Second, hangUpScript, "sh", id)
}
