// Command hostreq prints the programs the root tests need and this host lacks,
// one "name<TAB>install command" per line. The commands are the ones Kild shows
// its users, so scripts/test-root.sh runs exactly what people are told to run.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"

	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

func main() {
	crun := hostreq.OCIRuntime
	crun.Binaries = []string{"crun"} // runc is enough for Kild, but crun is what it prefers, so it is what gets tested
	missing := false
	for _, r := range []require.Requirement{hostreq.Containerd, crun, hostreq.IPRoute, hostreq.NFTables, hostreq.WireGuard, hostreq.Btrfs, hostreq.ZFS, hostreq.UIDMap} {
		s := require.Explain(r, require.LocalFacts(), require.Detect(context.Background(), r, exec.LookPath, nil))
		switch {
		case s.Met:
		case s.Recipe == "":
			missing = true
			fmt.Fprintf(os.Stderr, "%s is missing and Kild has no install command for this system (%s): %s\n", r.Name, require.LocalFacts().OSName, r.DocsURL)
		default:
			fmt.Printf("%s\t%s\n", r.Name, s.Recipes[0].Command)
		}
	}
	if missing {
		os.Exit(1)
	}
}
