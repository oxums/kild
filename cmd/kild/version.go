package main

import (
	"fmt"
	"runtime/debug"

	"github.com/spf13/cobra"
)

// Set by goreleaser: -X main.version=… -X main.commit=… -X main.date=…
var (
	version = "dev"
	commit  = ""
	date    = ""
)

func versionString() string {
	c := commit
	if c == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				if s.Key == "vcs.revision" && len(s.Value) >= 7 {
					c = s.Value[:7]
				}
			}
		}
	}
	if c == "" {
		return version
	}
	return version + "+" + c
}

func init() {
	root.Version = versionString()
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Run: func(cmd *cobra.Command, args []string) {
			m, merr := detectMode()
			if flagJSON {
				out := map[string]any{"version": versionString(), "date": date, "slim": slimBuild, "mode": m}
				if merr != nil {
					out["modeError"] = merr.Error()
				}
				_ = printJSON(out)
				return
			}
			fmt.Printf("kild %s", versionString())
			if date != "" {
				fmt.Printf(" (%s)", date)
			}
			fmt.Println()
			// The mode and why (D176): "instance mode: /etc/kild/instances/kild.json".
			if merr != nil {
				fmt.Println("mode: unknown:", merr.Error())
				return
			}
			fmt.Printf("%s mode: %s\n", m.Mode, m.Why)
			if m.Hint != "" {
				fmt.Println(m.Hint)
			}
		},
	})
}
