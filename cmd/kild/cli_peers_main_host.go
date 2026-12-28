//go:build !usercli

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// The cut-off without the server and without a session, as kild sso unlock does it: whoever has the data
// directory is the root of trust. It needs no master key, which may be kept elsewhere: nothing it touches
// is sealed or opened. A server that runs beside it notices at every request, and ends what is open as
// soon as it takes the job that this leaves (sso.JobCutOff).
func init() {
	cutOffHere = func(ctx context.Context, dataDir string, ask func(hostCut) error) (*hostCut, error) {
		problem := func(err error) error {
			if p, ok := errors.AsType[*sso.Problem](err); ok {
				return &cliError{What: p.Title, Why: p.Detail, Code: p.Code, err: err}
			}
			if errors.Is(err, fs.ErrPermission) {
				return &cliError{What: "Not allowed to open " + dataDir, Why: "Kild's data belongs to the user its service runs as.", Fix: "Run it as root:", Cmd: cutOffAsRoot(dataDir), Code: "permission_denied", err: err}
			}
			return err
		}
		boot, err := bootConfig(dataDir)
		if err != nil {
			return nil, problem(err)
		}
		cut := &hostCut{Database: filepath.Join(dataDir, "kild.db"), InUse: true}
		if engine := sqlite.SetEngine.Get(boot, config.Instance); engine != "sqlite" {
			cut.Database = "the " + engine + " database that " + dataDir + " names" // its address has a password in it
		} else if _, err := os.Stat(cut.Database); errors.Is(err, fs.ErrNotExist) {
			return nil, &cliError{What: "There is no Kild database at " + cut.Database, Why: "The server keeps its data somewhere else.", Fix: "Name its data directory:", Cmd: "sudo kild peers main cut-off --data /var/lib/kild", Code: "no_database"}
		} else if err != nil {
			return nil, problem(err)
		} else {
			cut.InUse = sqliteInUse(cut.Database)
		}
		st, err := openConfiguredStore(ctx, dataDir, boot, nil)
		if err != nil {
			return nil, problem(err)
		}
		defer func() { _ = st.Close() }()
		name, would, err := sso.WouldCutOff(ctx, st, time.Now())
		if err != nil {
			return nil, problem(err)
		}
		cut.Name, cut.End = name, hostEnd(would)
		if err := ask(*cut); err != nil {
			return nil, err
		}
		end, err := sso.CutOffMain(ctx, st, nil, nil, time.Now())
		if err != nil {
			return nil, problem(err)
		}
		cut.State, cut.End = end.Why, hostEnd(*end)
		return cut, nil
	}
}

func hostEnd(e sso.MainEnd) *apiMainEnd {
	return &apiMainEnd{At: e.At, By: e.By, Sessions: e.Sessions, Made: e.Made, Accesses: e.Accesses, SignIns: e.SignIns, Accounts: e.Accounts}
}
