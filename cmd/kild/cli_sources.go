package main

// kild sources: the GitHub Apps this instance deploys through, where they are
// installed, and whether approve-from-GitHub works (the App's checks: write
// permission, core/gates/access.go).

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

type apiSourceAccess struct {
	InstanceID     string `json:"instanceId"`
	AppName        string `json:"appName"`
	Permission     string `json:"permission"`
	Ready          bool   `json:"ready"`
	Pending        string `json:"pending"`
	AppGranted     bool   `json:"appGranted"`
	AppSettingsURL string `json:"appSettingsUrl"`
	Installations  []struct {
		Account     string `json:"account"`
		Granted     bool   `json:"granted"`
		Suspended   bool   `json:"suspended"`
		SettingsURL string `json:"settingsUrl"`
	} `json:"installations"`
	Error string `json:"error"`
}

type apiGitHubSources struct {
	WebhooksReachable bool `json:"webhooksReachable"`
	Apps              []struct {
		InstanceID    string `json:"instanceId"`
		Name          string `json:"name"`
		AppName       string `json:"appName"`
		Slug          string `json:"slug"`
		Problem       string `json:"problem"`
		RepoCount     int    `json:"repoCount"`
		Installations []struct {
			Account   string `json:"account"`
			RepoCount int    `json:"repoCount"`
			Suspended bool   `json:"suspended"`
		} `json:"installations"`
		Access *apiSourceAccess `json:"access"`
	} `json:"apps"`
}

func init() {
	var check bool
	cmd := &cobra.Command{
		Use:   "sources",
		Short: "GitHub Apps, where they are installed, and whether approve-from-GitHub works",
		Long: `Lists the instance's GitHub Apps with their installations and repository counts, and
whether each App can put Approve and Reject buttons on commits (it needs the
"checks: write" permission, and every installation must accept it). Apps created
before Kild asked for it lack it: the output names the step left and the exact page
that does it. --check asks GitHub again instead of the cache (gates.github.access_recheck).

Exit code: 0, or 2 when approve-from-GitHub lacks a permission.`,
		Example: `  kild sources
  kild sources --check
  kild sources --json | jq '.apps[].access'`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			q := url.Values{}
			if check {
				q.Set("refresh", "true")
			}
			var s apiGitHubSources
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/sources/github", q, nil, &s); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(s)
			}
			if len(s.Apps) == 0 {
				stdout.step("github", gInfo, "no GitHub App yet: an admin creates one in Settings › Sources › Create GitHub App")
				return nil
			}
			missing := false
			for _, a := range s.Apps {
				name := firstNonEmpty(a.AppName, a.Name)
				if a.Problem != "" {
					stdout.step(name, gWarn, a.Problem)
					continue
				}
				stdout.step(name, gOK, fmt.Sprintf("%s · %s", repos(a.RepoCount), plural(len(a.Installations), "installation")))
				for _, in := range a.Installations {
					note := repos(in.RepoCount)
					if in.Suspended {
						note = "suspended"
					}
					stdout.step("  "+in.Account, gNone, note)
				}
				if a.Access != nil && !printAccess(a.Access) {
					missing = true
				}
			}
			if missing {
				return exitCode(2)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "ask GitHub now instead of the cache (after changing the App's permissions)")
	cmd.AddCommand(cli(sourcesURLsCmd()))
	root.AddCommand(cli(clientFlags(cmd)))
}

type apiGitHubHookView struct {
	Current struct {
		URL         string   `json:"url"`
		HomepageURL string   `json:"homepageUrl"`
		Events      []string `json:"events"`
		SettingsURL string   `json:"settingsUrl"`
	} `json:"current"`
	Want struct {
		WebhookBase  string   `json:"webhookBase"`
		HomepageURL  string   `json:"homepageUrl"`
		SetupURL     string   `json:"setupUrl"`
		CallbackURLs []string `json:"callbackUrls"`
		WebhookURL   string   `json:"webhookUrl"`
	} `json:"want"`
	WebhookDiffers  bool     `json:"webhookDiffers"`
	HomepageDiffers bool     `json:"homepageDiffers"`
	NoEvents        bool     `json:"noEvents"`
	WantEvents      []string `json:"wantEvents"`
}

// kild sources urls: an App's URLs on GitHub against build.callback_url and build.webhook_url (D141).
func sourcesURLsCmd() *cobra.Command {
	var callback, webhook string
	var apply bool
	cmd := &cobra.Command{
		Use:   "urls [instance]",
		Short: "Compare a GitHub App's URLs with the configured addresses, and point its webhook here",
		Long: `Reads the App's webhook URL, homepage and events from GitHub and compares them with
build.callback_url and build.webhook_url (or --callback and --webhook). --apply sets the
webhook URL through GitHub's API. GitHub's API can't change the homepage, callback and
setup URLs: the output lists them with the App's settings page to paste them on.
The instance can be left out when there is one GitHub App. Admins only.

Exit code: 0 when everything matches, 2 when something differs.`,
		Example: `  kild sources urls
  kild sources urls --webhook https://hooks.example.com --apply
  kild config set build.webhook_url https://hooks.example.com && kild sources urls --apply`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			inst := ""
			if len(args) == 1 {
				inst = args[0]
			} else {
				var s apiGitHubSources
				if err := c.do(cmd.Context(), http.MethodGet, "/v1/sources/github", nil, nil, &s); err != nil {
					return err
				}
				switch len(s.Apps) {
				case 0:
					return fmt.Errorf("no GitHub App yet: an admin creates one in Settings › Sources › Create GitHub App")
				case 1:
					inst = s.Apps[0].InstanceID
				default:
					var ids []string
					for _, a := range s.Apps {
						ids = append(ids, a.InstanceID)
					}
					return fmt.Errorf("there are %d GitHub Apps; name one: kild sources urls <%s>", len(s.Apps), strings.Join(ids, "|"))
				}
			}
			path := "/v1/sources/github/" + url.PathEscape(inst) + "/urls"
			var v apiGitHubHookView
			if apply {
				err = c.do(cmd.Context(), http.MethodPost, path, nil, map[string]string{"callbackUrl": callback, "webhookUrl": webhook}, &v)
			} else {
				q := url.Values{}
				if callback != "" {
					q.Set("callbackUrl", callback)
				}
				if webhook != "" {
					q.Set("webhookUrl", webhook)
				}
				err = c.do(cmd.Context(), http.MethodGet, path, q, nil, &v)
			}
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(v)
			}
			ok := true
			switch {
			case v.Want.WebhookURL == "":
				stdout.step("webhook", gWarn, v.Want.WebhookBase+" is a local address: GitHub can't deliver webhooks, so Kild polls. Set build.webhook_url to a public https address")
			case v.WebhookDiffers:
				ok = false
				stdout.step("webhook", gWarn, fmt.Sprintf("GitHub delivers to %s, should be %s: kild sources urls --apply", firstNonEmpty(v.Current.URL, "nowhere"), v.Want.WebhookURL))
			default:
				stdout.step("webhook", gOK, v.Current.URL)
			}
			if v.NoEvents && v.Want.WebhookURL != "" {
				ok = false
				stdout.step("events", gWarn, "the App's webhook is off: on its settings page tick Webhook › Active and subscribe to "+strings.Join(v.WantEvents, ", "))
			}
			if v.HomepageDiffers {
				ok = false
			}
			stdout.step("paste on GitHub", gInfo, v.Current.SettingsURL)
			stdout.printf("  Homepage URL   %s\n", v.Want.HomepageURL)
			for _, u := range v.Want.CallbackURLs {
				stdout.printf("  Callback URL   %s\n", u)
			}
			stdout.printf("  Setup URL      %s\n", v.Want.SetupURL)
			if !ok {
				return exitCode(2)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&callback, "callback", "", "callback address to compare with (default build.callback_url)")
	cmd.Flags().StringVar(&webhook, "webhook", "", "webhook address to use (default build.webhook_url)")
	cmd.Flags().BoolVar(&apply, "apply", false, "point the App's webhook at the webhook address through GitHub's API")
	return clientFlags(cmd)
}

// printAccess prints approve-from-GitHub's state; false when a step is left.
func printAccess(a *apiSourceAccess) bool {
	switch {
	case a.Ready:
		stdout.step("approvals", gOK, "approve from GitHub works ("+a.Permission+")")
		return true
	case a.Error != "":
		stdout.step("approvals", gWarn, "couldn't ask GitHub about "+a.Permission+": "+a.Error)
		return true
	case a.Pending == "app":
		stdout.step("approvals", gWarn, "step 1 of 2: the App lacks "+a.Permission+". Its owner sets Repository permissions › Checks to “Read and write” and saves:")
		stdout.printf("%s\n", a.AppSettingsURL)
	default:
		stdout.step("approvals", gOK, "step 1 of 2: the App has "+a.Permission)
	}
	var waiting []string
	for _, in := range a.Installations {
		if !in.Granted && !in.Suspended {
			waiting = append(waiting, in.Account)
		}
	}
	stdout.step("approvals", gWarn, "step 2 of 2: accept the new permission on "+strings.Join(waiting, ", ")+" (an owner of each):")
	for _, in := range a.Installations {
		if !in.Granted && !in.Suspended {
			stdout.printf("%s\n", in.SettingsURL)
		}
	}
	stdout.step("then", gInfo, "kild sources --check")
	return false
}

func repos(n int) string {
	if n == 1 {
		return "1 repository"
	}
	return fmt.Sprintf("%d repositories", n)
}
