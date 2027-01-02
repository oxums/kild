package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// workflowChecks says how the calls of a webhook are checked.
var workflowChecks = map[string]string{
	"open":     "not at all: anyone with the address can start the workflow",
	"secret":   "by a secret in the header Authorization: Bearer … or X-Webhook-Secret",
	"github":   "by GitHub's signature",
	"stripe":   "by Stripe's signature",
	"standard": "by the signature of Standard Webhooks",
}

type apiWebhookCall struct {
	At          time.Time
	Status      int
	Reason, Run string
	Bytes       int64
	Test        bool
	Times       int
}

func (c *apiWebhookCall) says() string {
	what := c.Reason
	if c.Status == http.StatusAccepted {
		what = "Started " + c.Run
	} else if c.Run != "" {
		what += " (" + c.Run + ")"
	}
	if c.Test {
		what = "Test. " + what
	}
	if c.Times > 1 {
		what = strconv.Itoa(c.Times) + " times: " + what
	}
	return what
}

// webhookCommand is `kild workflows webhook`.
func webhookCommand() *cobra.Command {
	var show, renew, fromStdin, atOnce, address, test bool
	var data string
	var headers []string
	c := &cobra.Command{Use: "webhook <workflow>", Short: "The address with which a service outside starts a workflow, its secret and its last calls",
		Long: "For a workflow whose code says { webhook: \"…\" }. Put the address in at the service that is to call it, and the secret too: Kild makes one for GitHub and for webhook: \"secret\". " +
			"Stripe and most senders of Standard Webhooks make it themselves, and you give it to Kild with --secret-stdin.",
		Example: "  kild workflows webhook deploy-docs --service api\n  kild workflows webhook deploy-docs --show-secret\n  echo \"$SECRET\" | kild workflows webhook invoice-paid --secret-stdin\n  kild workflows webhook deploy-docs --test --data '{\"ref\":\"refs/heads/main\"}' --header X-GitHub-Event=push",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(flagStr(cmd, "service"))
			if err != nil {
				return err
			}
			path, ctx := "/v1/services/"+url.PathEscape(r.ID)+"/workflows/"+url.PathEscape(args[0])+"/webhook", cmd.Context()
			var raw json.RawMessage
			switch {
			case test:
				body := map[string]any{}
				d, err := workflowData(data, cmd.InOrStdin())
				if err != nil {
					return err
				}
				if d != nil {
					body["data"] = d
				}
				more := map[string]string{}
				for _, h := range headers {
					name, value, ok := strings.Cut(h, "=")
					if !ok {
						return &cliError{What: "--header " + oneLine(h, 60) + " has no value", Fix: "Write the name, = and the value:", Cmd: "--header X-GitHub-Event=push", Code: "usage"}
					}
					more[name] = value
				}
				if len(more) > 0 {
					body["headers"] = more
				}
				if err := s.c.do(ctx, http.MethodPost, path+"/test", nil, body, &raw); err != nil {
					return err
				}
				var o apiWebhookCall
				if done, err := rawOut(raw, &o); done || err != nil {
					return err
				}
				if o.Status >= 300 {
					return &cliError{What: "The call was refused with status " + strconv.Itoa(o.Status), Why: o.Reason, Fix: "Look at the webhook:", Cmd: "kild workflows webhook " + quoteArg(args[0]), Code: "failed"}
				}
				stdout.step("test", gOK, o.says())
				return nil
			case renew || fromStdin:
				body := map[string]any{"now": atOnce}
				if fromStdin {
					secret, err := readSecret("secret", "Signing secret of the sender", "secret-stdin", commandLine(), true)
					if err != nil {
						return err
					}
					body["secret"] = secret
				} else if err := confirmDanger("make a new secret for the webhook of "+args[0]+": its sender has to get it too", args[0], commandLine()); err != nil {
					return err
				}
				if err := s.c.do(ctx, http.MethodPost, path+"/secret", nil, body, &raw); err != nil {
					return err
				}
			case show:
				if err := s.c.do(ctx, http.MethodPost, path+"/reveal-secret", url.Values{"confirm": {"true"}}, nil, &raw); err != nil {
					return err
				}
			case address:
				if err := confirmDanger("give the webhook of "+args[0]+" a new address: calls to the one before are refused at once", args[0], commandLine()); err != nil {
					return err
				}
				if err := s.c.do(ctx, http.MethodPost, path+"/address", nil, nil, &raw); err != nil {
					return err
				}
			default:
				if err := s.c.do(ctx, http.MethodGet, path, nil, nil, &raw); err != nil {
					return err
				}
			}
			if show || renew || fromStdin {
				var o struct {
					Secret    string
					PrevUntil *time.Time
				}
				if done, err := rawOut(raw, &o); done || err != nil {
					return err
				}
				if fromStdin {
					stdout.step("secret", gOK, "Calls are checked with it from now on")
				} else {
					stdout.step("secret", gNone, o.Secret)
				}
				if o.PrevUntil != nil {
					stdout.note("", "The one before it works too until "+o.PrevUntil.Local().Format("Mon Jan 2 15:04"))
				}
				return nil
			}
			var o struct {
				Address, Check    string
				Reachable, Secret bool
				SecretAt          *time.Time
				Calls             []apiWebhookCall
			}
			if done, err := rawOut(raw, &o); done || err != nil {
				return err
			}
			stdout.step("address", gNone, o.Address)
			g := gNone
			if o.Check == "open" {
				g = gWarn
			}
			stdout.step("checked", g, firstNonEmpty(workflowChecks[o.Check], o.Check))
			if !o.Reachable {
				stderr.step("private", gWarn, "Nobody on the internet can reach this address. Give Kild a public one: kild config set server.public_url https://…")
			}
			if o.Check != "open" && !o.Secret {
				stderr.step("no secret", gWarn, "Every call is refused until you give Kild the sender's secret: kild workflows webhook "+quoteArg(args[0])+" --secret-stdin")
			}
			if len(o.Calls) == 0 {
				stdout.note("", "No call since Kild was started. Try it out: kild workflows webhook "+quoteArg(args[0])+" --test")
				return nil
			}
			stdout.blank()
			rows := make([][]string, len(o.Calls))
			for i, c := range o.Calls {
				rows[i] = []string{ago(c.At), strconv.Itoa(c.Status), humanBytes(c.Bytes), oneLine(c.says(), 120)}
			}
			table(stdout, []string{"CALLED", "STATUS", "SIZE", "WHAT BECAME OF IT"}, rows)
			return nil
		}}
	f := c.Flags()
	f.StringP("service", "s", "", "the service that has the workflow: name, env/name or id")
	f.BoolVar(&show, "show-secret", false, "print the secret, to put it in at the sender")
	f.BoolVar(&renew, "new-secret", false, "make a new secret and print it; the one before works a while longer (workflows.webhook.secret_overlap)")
	f.BoolVar(&fromStdin, "secret-stdin", false, "take the secret that the sender made, from standard input")
	f.BoolVar(&atOnce, "at-once", false, "with --new-secret or --secret-stdin: the one before stops working now")
	f.BoolVar(&address, "new-address", false, "give it another address; calls to the one before are refused at once")
	f.BoolVar(&test, "test", false, "start a real run through the webhook, as its sender would")
	f.StringVar(&data, "data", "", "with --test: the body, as JSON, @file or - for standard input")
	f.StringSliceVar(&headers, "header", nil, "with --test: one more header, as name=value (repeatable)")
	c.MarkFlagsMutuallyExclusive("show-secret", "new-secret", "secret-stdin", "new-address", "test")
	_ = c.RegisterFlagCompletionFunc("service", completeServices)
	return c
}
