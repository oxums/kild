package main

// kild service set: the settings of a service, by the names project files use.

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

func serviceSetCmd() *cobra.Command {
	var o editOpts
	c := &cobra.Command{
		Use: "set [service] setting=value...", Short: "Change settings of a service, applied at once",
		Long: `Changes one or more settings of a service and applies just that. The names are the ones of
project files and the API: pauseWhenSleeping, sleepAfter, replicas. A value is read as the setting
wants it (a number, true or false, text); lists and objects are JSON. Nothing after the = puts the
default back. Variables have a command of their own: kild service variables set.`,
		Example:           "  kild service set web pauseWhenSleeping=true\n  kild service web set sleepWhenIdle=true sleepAfter=900\n  kild service web set sleepAfter= --stage",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := ""
			if !strings.Contains(args[0], "=") {
				ref, args = args[0], args[1:]
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service(ref)
			if err != nil {
				return err
			}
			var v struct {
				Schemas map[string]struct {
					Properties map[string]configField `json:"properties"`
				} `json:"configSchemas"`
			}
			if err := s.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/view"), nil, nil, &v); err != nil {
				return err
			}
			set, err := parseSettings(r.Name, v.Schemas[r.Kind].Properties, args)
			if err != nil {
				return err
			}
			res, err := s.edit(e, r.ID, map[string]any{"op": "update", "resourceId": r.ID, "patch": map[string]any{"config": set}}, false, o)
			if err != nil {
				return err
			}
			names := slices.Sorted(maps.Keys(set))
			return printEdit("set "+strings.Join(names, ", ")+" on "+r.Name, res, "kild service apply "+quoteArg(r.Name), "kild service "+quoteArg(r.Name)+" logs -f")
		},
	}
	addEditFlags(c, &o)
	return verb(c)
}

type configField struct {
	Type any `json:"type"` // a name, or a list of them
}

// parseSettings reads setting=value pairs by the config schema of the service.
// The server keeps names it does not know, so a typo has to end here.
func parseSettings(service string, fields map[string]configField, args []string) (map[string]any, error) {
	if len(args) == 0 {
		return nil, &cliError{What: "No setting given", Why: "Each one is written as its name, an equals sign and the value.", Fix: "For example:", Cmd: "kild service set " + quoteArg(service) + " pauseWhenSleeping=true", Code: "usage"}
	}
	out := map[string]any{}
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok || k == "" {
			return nil, &cliError{What: fmt.Sprintf("%q is not setting=value", a), Why: "Each one is written as its name, an equals sign and the value.", Fix: "For example:", Cmd: "kild service set " + quoteArg(service) + " pauseWhenSleeping=true", Code: "usage"}
		}
		f, known := fields[k]
		if !known {
			names := slices.Sorted(maps.Keys(fields))
			for _, n := range names {
				if levenshtein(strings.ToLower(n), strings.ToLower(k)) <= 2 {
					return nil, &cliError{What: service + " has no setting " + k, Why: "The closest one is " + n + ".", Fix: "Set that one:", Cmd: "kild service set " + quoteArg(service) + " " + quoteArg(n+"="+v), Code: "setting_unknown"}
				}
			}
			return nil, &cliError{What: service + " has no setting " + k, Why: "It has: " + strings.Join(names, ", ") + ".", Fix: "Use one of those names. A variable is set with:", Cmd: "kild service variables set " + quoteArg(service) + " " + quoteArg(k+"="+v), Code: "setting_unknown"}
		}
		switch {
		case v == "":
			out[k] = nil // the default again
		case f.Type != "string" && json.Valid([]byte(v)):
			out[k] = json.RawMessage(v)
		default:
			out[k] = v // text, or something the server says why it does not fit
		}
	}
	return out, nil
}
