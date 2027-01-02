package doctor

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"github.com/lu2000luk/kild/core/initsys"
)

// swapCmd adds a 2 GB swap file that is there after a restart too (host.memory), as scripts/install.sh does.
const swapCmd = "sudo fallocate -l 2G /swapfile && sudo chmod 600 /swapfile && sudo mkswap /swapfile && sudo swapon /swapfile && echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab"

// agentStateCheck (D51): the root agent's state directory must be a real,
// root-owned directory with mode 0700, so the root agent never follows a link
// or writes into a directory the unprivileged kild user can change.
func (p *Probe) agentStateCheck(dir string) Check {
	c := Check{ID: "host.agent_state", Group: GroupHost, Title: "Agent state directory"}
	q := shellQuote(dir)
	mode, uid, err := p.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		c.Status, c.Value = Skip, "not created yet"
		c.Detail = dir + " doesn't exist yet: the agent creates it, root-owned with mode 0700, on first start."
	case err != nil:
		c.Status, c.Value = Skip, "not checked"
		c.Detail = fmt.Sprintf("Couldn't inspect %s: %v.", dir, err)
		c.Fix = "Run kild doctor with sudo."
	case mode&fs.ModeSymlink != 0:
		c.Status, c.Value = Fail, "symlink"
		c.Detail = dir + " is a symbolic link. The agent runs as root and would follow it wherever it points, so whoever planted it could make root write there."
		c.Fix = "Remove the link and restart the agent, which recreates the directory root-owned with mode 0700."
		c.Command = "sudo rm " + q + " && " + initsys.Detect(p.FS).Restart("kild-agent")
	case !mode.IsDir():
		c.Status, c.Value = Fail, "not a directory"
		c.Detail = dir + " exists but isn't a directory, so the agent can't keep its state there."
		c.Fix = "Look at what it is, remove it, and restart the agent, which recreates it as a root-owned directory."
		c.Command = "sudo rm " + q + " && " + initsys.Detect(p.FS).Restart("kild-agent")
	case uid != 0 || mode.Perm()&0o077 != 0:
		c.Status, c.Value = Fail, fmt.Sprintf("owner uid %d, mode %04o", uid, mode.Perm())
		c.Detail = dir + " must be owned by root with mode 0700: anyone else who can write to it could change what the root agent reads and runs."
		c.Fix = "Give it back to root and remove group and other access."
		c.Command = "sudo chown root:root " + q + " && sudo chmod 0700 " + q
		c.Offer = OfferYes
	default:
		c.Status, c.Value = OK, "root, 0700"
		c.Detail = dir
	}
	return c
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellQuote quotes s for a POSIX shell when it needs it.
func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
