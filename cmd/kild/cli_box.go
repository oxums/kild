package main

// kild box [image]: a fresh sandbox and a terminal in it, no questions asked
// (like `docker run --rm -it`). A progress bar shows only while the server
// pulls the image.

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type boxPull struct {
	Phase         string  `json:"phase"`
	DoneBytes     int64   `json:"doneBytes"`
	TotalBytes    int64   `json:"totalBytes"`
	LayersUnknown int     `json:"layersUnknown"`
	EtaMs         int64   `json:"etaMs"`
	BytesPerSec   float64 `json:"bytesPerSec"`
}

type boxSandbox struct {
	ID            string   `json:"id"`
	Image         string   `json:"image"`
	State         string   `json:"state"`
	Message       string   `json:"message"`
	EnvironmentID string   `json:"environmentId"`
	Pull          *boxPull `json:"pull"`
}

// boxPoll is how often kild box asks how the start is going.
const boxPoll = 300 * time.Millisecond

func init() {
	var env string
	var rm, forever bool
	cmd := &cobra.Command{
		Use:   "box [image]",
		Short: "Start a sandbox and open a terminal in it",
		Long: `Creates a sandbox and opens a terminal in it at once, over HTTPS like kild shell.
The image is any registry image (python:3.13, ghcr.io/org/img), or a bare word naming one
of the sandbox presets (ubuntu, alpine, ai-debian, build-debian: sandbox.image.presets and
sandbox.image.more_presets); a bare word that names no preset is a registry image. No image:
the server's sandbox.image. It goes in the attached directory's environment, or
--env, or your first environment that isn't protected. It is named box-<6 characters> and
keeps running after you leave until its timeout (sandbox.timeout), which deletes it with no
snapshot; --rm deletes it when you leave, and --run-forever keeps it until you delete it.`,
		Example: `  kild box
  kild box ubuntu
  kild box ai-debian
  kild box python:3.13
  kild box node:22 --rm
  kild box ubuntu --run-forever
  kild box --env staging
  kild box pool`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBox(cmd, first(args), env, rm, forever)
		},
	}
	cmd.Flags().StringVar(&env, "env", "", "environment name or id; env KILD_ENV")
	cmd.Flags().BoolVar(&rm, "rm", false, "delete the sandbox when you leave the terminal")
	cmd.Flags().BoolVar(&forever, "run-forever", false, "no timeout deletes it, until you do")
	cmd.MarkFlagsMutuallyExclusive("rm", "run-forever")
	_ = cmd.RegisterFlagCompletionFunc("env", completeEnvs)
	cmd.AddCommand(boxPoolCommand())
	root.AddCommand(cli(clientFlags(cmd)))
}

func runBox(cmd *cobra.Command, image, envArg string, rm, forever bool) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	envID, envName, err := boxEnv(ctx, c, envArg)
	if err != nil {
		return err
	}
	if image, err = boxImage(ctx, c, envID, image); err != nil {
		return err
	}
	sp := stderr.spin("box", "Creating a sandbox in "+envName+"…")
	var sb boxSandbox
	if err := c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(envID)+"/sandboxes", url.Values{"wait": {"false"}}, map[string]any{"image": image, "name": boxName(), "deleteOnTimeout": true, "runForever": forever}, &sb); err != nil {
		sp.end(gFail, "")
		return err
	}
	// Ctrl+C before the terminal opens: the sandbox was never used, so remove it.
	cleanup := func() {
		_ = c.do(context.WithoutCancel(ctx), http.MethodDelete, "/v1/sandboxes/"+url.PathEscape(sb.ID), nil, nil, nil)
	}
	for sb.State == "creating" {
		sp.set(boxProgress(&sb))
		select {
		case <-ctx.Done():
			sp.end(gNone, "")
			cleanup()
			return ctx.Err()
		case <-time.After(boxPoll):
		}
		if err := c.do(ctx, http.MethodGet, "/v1/sandboxes/"+url.PathEscape(sb.ID), nil, nil, &sb); err != nil {
			if errors.Is(err, context.Canceled) {
				sp.end(gNone, "")
				cleanup()
			} else {
				sp.end(gFail, "")
			}
			return err
		}
	}
	if sb.State != "running" {
		sp.end(gFail, "")
		why := sb.Message
		if why == "" {
			why = "It ended in state " + sb.State + "."
		}
		return &cliError{What: "The sandbox didn't start", Why: why, Fix: "Check the image name, or open the sandbox in the dashboard for its log. Remove it with the dashboard's Delete.", Code: "sandbox_failed"}
	}
	sp.end(gOK, "Sandbox "+sb.ID+stderr.paint(rDim, stderr.dot()+sb.Image+stderr.dot()+envName))

	code, err := runShell(ctx, &service{c: c, id: sb.ID, name: sb.ID}, -1, "", 10)
	if rm {
		if derr := c.do(context.WithoutCancel(ctx), http.MethodDelete, "/v1/sandboxes/"+url.PathEscape(sb.ID), nil, nil, nil); derr != nil {
			stderr.step("box", gWarn, "Couldn't delete "+sb.ID+": "+derr.Error())
		} else {
			stderr.step("box", gOK, "Deleted "+sb.ID)
		}
	} else if err == nil {
		until := "its timeout deletes it"
		if forever {
			until = "you delete it"
		}
		stderr.note("box", "Still running until "+until+". Back in: "+stderr.paint(rAccent, "kild shell "+sb.ID))
	}
	if err != nil {
		return err
	}
	if code != 0 {
		os.Exit(int(code))
	}
	return nil
}

// boxEnv picks the environment: --env, then the attached directory's, then the
// first one that isn't protected (a throwaway box shouldn't land in production).
func boxEnv(ctx context.Context, c *apiClient, want string) (id, name string, err error) {
	if want == "" {
		if l, _ := findLink("."); l != nil && l.EnvironmentID != "" && (l.Server == "" || sameServer(l.Server, c.base.String())) {
			return l.EnvironmentID, l.ProjectName + " / " + l.EnvironmentName, nil
		}
	}
	ps, es, err := listProjects(ctx, c)
	if err != nil {
		return "", "", err
	}
	pname := map[string]string{}
	for _, p := range ps {
		pname[p.ID] = p.Name
	}
	if want != "" {
		e, err := match("environment", want, es, func(e apiEnv) string { return e.ID }, func(e apiEnv) string { return e.Name })
		if err != nil {
			return "", "", err
		}
		return e.ID, pname[e.ProjectID] + " / " + e.Name, nil
	}
	for _, p := range ps { // project order, as the dashboard lists them
		for _, e := range es {
			if e.ProjectID == p.ID && !e.Protected {
				return e.ID, p.Name + " / " + e.Name, nil
			}
		}
	}
	return "", "", &cliError{What: "No environment for the sandbox", Why: "You have no environment that isn't protected (or none at all).", Fix: "Name one, or create a project in the dashboard:", Cmd: "kild box --env <environment>", Code: "no_envs"}
}

// boxImage turns a bare word into a preset's image: "ubuntu" matches the preset named
// Ubuntu (or tagged base-ubuntu), "ai-debian" the one named "AI · Debian". Presets win
// over the registry's own bare names; a tag, registry or digest is used as given.
func boxImage(ctx context.Context, c *apiClient, envID, image string) (string, error) {
	if image == "" || strings.ContainsAny(image, "/:@") {
		return image, nil
	}
	var list struct {
		Defaults struct {
			Presets     []struct{ Name, Image string } `json:"presets"`
			MorePresets []struct{ Name, Image string } `json:"morePresets"`
		} `json:"defaults"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+url.PathEscape(envID)+"/sandboxes", nil, nil, &list); err != nil {
		return "", err
	}
	want := boxSlug(image)
	for _, p := range append(list.Defaults.Presets, list.Defaults.MorePresets...) {
		tag := p.Image[strings.LastIndex(p.Image, ":")+1:]
		if boxSlug(p.Name) == want || tag == want || strings.TrimPrefix(tag, "base-") == want {
			return p.Image, nil
		}
	}
	return image, nil
}

// boxSlug lower-cases s and joins its words with dashes: "AI · Debian" is "ai-debian".
func boxSlug(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}), "-")
}

// boxProgress is the spinner text: a bar while the image downloads.
func boxProgress(sb *boxSandbox) string {
	p := sb.Pull
	if p == nil || p.Phase == "" || p.Phase == "done" {
		return "Starting the sandbox…"
	}
	if p.Phase != "downloading" || p.TotalBytes <= 0 {
		return map[string]string{"resolving": "Looking up ", "extracting": "Unpacking "}[p.Phase] + sb.Image + "…"
	}
	frac := min(float64(p.DoneBytes)/float64(p.TotalBytes), 1)
	const w = 20
	n := int(frac * w)
	bar := strings.Repeat("█", n) + strings.Repeat("░", w-n)
	s := fmt.Sprintf("Pulling %s  %s %3.0f%%%s%s of %s", sb.Image, stderr.paint(rAccent, bar), frac*100, stderr.dot(), humanBytes(p.DoneBytes), humanBytes(p.TotalBytes))
	if p.LayersUnknown > 0 {
		s += "+"
	}
	if p.EtaMs > 0 {
		s += stderr.dot() + (time.Duration(p.EtaMs) * time.Millisecond).Round(time.Second).String() + " left"
	}
	return s
}

// boxName is box- and 6 random characters, so boxes stand out in the sandbox list.
func boxName() string { return "box-" + strings.ToLower(rand.Text()[:6]) }
