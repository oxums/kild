//go:build !usercli

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// hostStore is the database of a data directory of this machine, without the server and without a session, as
// kild sso unlock has it: whoever has the directory is the root of trust. It has no master key, which may be
// kept elsewhere, so nothing sealed can be read or written with it.
type hostStore struct {
	*sqlite.Store
	name         string // what to call it
	inUse        bool   // a server has it open, or that cannot be seen from here
	dir, command string
}

// openHere opens it for command, which its errors name again.
func openHere(ctx context.Context, dataDir, command string) (*hostStore, error) {
	h := &hostStore{name: filepath.Join(dataDir, "kild.db"), inUse: true, dir: dataDir, command: command}
	boot, err := bootConfig(dataDir)
	if err != nil {
		return nil, h.problem(err)
	}
	if engine := sqlite.SetEngine.Get(boot, config.Instance); engine != "sqlite" {
		h.name = "the " + engine + " database that " + dataDir + " names" // its address has a password in it
	} else if _, err := os.Stat(h.name); errors.Is(err, fs.ErrNotExist) {
		return nil, &cliError{What: "There is no Kild database at " + h.name, Why: "The server keeps its data somewhere else.", Fix: "Name its data directory:", Cmd: "sudo " + command + " --data /var/lib/kild", Code: "no_database"}
	} else if err != nil {
		return nil, h.problem(err)
	} else {
		h.inUse = sqliteInUse(h.name)
	}
	if h.Store, err = openConfiguredStore(ctx, dataDir, boot, nil); err != nil {
		return nil, h.problem(err)
	}
	return h, nil
}

func (h *hostStore) problem(err error) error {
	if errors.Is(err, fs.ErrPermission) {
		return &cliError{What: "Not allowed to open " + h.dir, Why: "Kild's data belongs to the user its service runs as.", Fix: "Run it as root:", Cmd: asRoot(h.command, h.dir), Code: "permission_denied", err: err}
	}
	return err
}
