package main

// kild nodes role: what a machine is for (core/api/ops_build_machines.go, D413).

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

const (
	roleBoth  = "services_and_builds" // both, for people
	buildsSee = "A machine that builds sees the source code, the build secrets and the logins for private base images of what it builds"
)

// forWhat is what a machine is for, in a word or two.
func (n *nodeView) forWhat() string {
	switch n.Role {
	case roleBoth:
		return "services, builds"
	case "":
		return "-" // an older server does not say
	case "none":
		return "nothing new"
	}
	return n.Role
}

func nodeRole(s string) (string, error) {
	switch s = strings.ToLower(s); s {
	case "both":
		return roleBoth, nil
	case "services", "builds", roleBoth:
		return s, nil
	}
	return "", &cliError{What: "A machine cannot be for " + s, Why: "It is for services, for builds, or for both.", Fix: "Name one of them:", Cmd: "kild nodes role <node> both", Code: "invalid"}
}

func pickRole(title string) (string, error) {
	stderr.note("", buildsSee+".")
	picked, err := pick("for", title, []choice{
		{roleBoth, "Services and builds", ""},
		{"services", "Services only", "databases, sandboxes and dev boxes too"},
		{"builds", "Builds only", "the images run on other machines"},
	})
	return picked.key, err
}

func nodeRoleCommand() *cobra.Command {
	return &cobra.Command{
		Use: "role <node> [services|builds|both]", Short: "Choose what a machine is for: services, builds or both",
		Long: `A machine that builds makes the images of all projects, so other machines have
their power for what they run. Kild picks one with the processor an image is for,
else one that emulates it, and brings the image to where it runs.

` + buildsSee + `.
Whoever controls that machine sees them too, and decides what is in the images.
A machine is for services only until you choose something else.

The server's own machine is called server. What runs on a machine stays there
when it is for builds only: a service moves with its next deployment.`,
		Example: `  kild nodes role node-1 both
  kild nodes role node-1 builds
  kild nodes role server services   # the server builds no more`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			role := ""
			switch {
			case len(args) == 2:
				role, err = nodeRole(args[1])
			case interactive():
				role, err = pickRole("What is " + args[0] + " for?")
			default:
				err = &cliError{What: "This is not complete", Why: "After the node comes what it is for: services, builds or both.", Fix: "For example:", Cmd: "kild nodes role " + quoteArg(args[0]) + " both", Code: "usage"}
			}
			if err != nil {
				return err
			}
			path, body := nodePath(args[0], "role"), map[string]string{"role": role}
			done, err := nodeConfirm(cmd.Context(), c, http.MethodPut, path, nil, body, "Change it?", "Yes, change it", "kild nodes role "+quoteArg(args[0])+" "+role)
			if err != nil {
				return err
			}
			if done {
				return showNode(cmd.Context(), c, http.MethodGet, nodePath(args[0], ""), nil, nil)
			}
			return showNode(cmd.Context(), c, http.MethodPut, path, url.Values{"confirm": {"true"}}, body)
		},
	}
}

// printRole says what a machine is for. That it cannot build is its state, or a warning.
func (n *nodeView) printRole() {
	words := map[string]string{
		roleBoth:   "Services and builds",
		"services": "Services only" + stdout.paint(rDim, stdout.dot()+"to build images there too: kild nodes role "+n.Name+" both"),
		"builds":   "Builds only",
		"none":     "Nothing new" + stdout.paint(rDim, stdout.dot()+"placement.use_server and build.nodes.use_server are off"),
	}[n.Role]
	if words == "" {
		return
	}
	stdout.step("for", gNone, words)
	if n.Via == "http" && (n.Role == roleBoth || n.Role == "builds") {
		stdout.note("", "Images arrive faster over TCP: kild nodes set "+n.Name+" --via tcp")
	}
}
