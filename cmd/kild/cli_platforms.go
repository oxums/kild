package main

// `kild platforms <image>`: what an image has builds for, asked by the server
// with its own registry logins (GET /v1/images/platforms), so the answer is
// the one a deploy gets.

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

func init() {
	var arch, project string
	cmd := &cobra.Command{
		Use:   "platforms <image>",
		Short: "Which CPU architectures an image has builds for",
		Long: "The server asks the image's registry, with the logins it has, and does not pull the image. With --arch the answer also says what to do when that build is missing. " +
			"Nothing known (a private image without a login, no network) is exit code 1: it does not mean that the build is missing.",
		Example: `  kild platforms mariadb:11
  kild platforms mariadb:11 --arch riscv64`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			q := url.Values{"ref": {args[0]}}
			if arch != "" {
				q.Set("architecture", arch)
			}
			if project != "" {
				s, err := newScope(cmd)
				if err != nil {
					return err
				}
				p, err := s.project(project)
				if err != nil {
					return err
				}
				q.Set("projectId", p.ID)
			}
			var out struct {
				Ref       string   `json:"ref"`
				Known     bool     `json:"known"`
				Reason    string   `json:"reason,omitempty"`
				Digest    string   `json:"digest,omitempty"`
				Platforms []string `json:"platforms"`
				Missing   string   `json:"missing,omitempty"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/images/platforms", q, nil, &out); err != nil {
				return err
			}
			if flagJSON && out.Known {
				return printJSON(out)
			}
			if !out.Known {
				return &cliError{What: "Nobody could tell what " + args[0] + " is built for", Why: strings.TrimSuffix(out.Reason, ".") + ".",
					Fix: "Check the name and the tag. A private image needs a login for its registry:", Cmd: "kild registry add <host>", Code: "platforms_unknown"}
			}
			for _, p := range out.Platforms {
				stdout.printf("%s\n", p)
			}
			if out.Missing != "" {
				stderr.step("warning", gWarn, out.Missing)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&arch, "arch", "", "the architecture it has to run on: amd64, arm64 or riscv64")
	cmd.Flags().StringVar(&project, "project", "", "read a private image with this project's registry logins")
	_ = cmd.RegisterFlagCompletionFunc("arch", cobra.FixedCompletions([]string{"amd64", "arm64", "riscv64"}, cobra.ShellCompDirectiveNoFileComp))
	root.AddCommand(cmd)
}
