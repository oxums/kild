package main

// kild ports suggest, and the port that kild service <name> domains takes when
// none is given (core/api ops_ports_suggest.go, D507).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

type cliSuggestedPort struct {
	Port      int      `json:"port"`
	Protocol  string   `json:"protocol"`
	From      []string `json:"from"`
	Loopback  bool     `json:"loopback"`
	Published []string `json:"published"`
}

type cliSuggestedPorts struct {
	Items  []cliSuggestedPort `json:"items"`
	Live   bool               `json:"live"`
	Reason string             `json:"reason"`
	Web    int                `json:"web"`
}

var portFrom = map[string]string{"listening": "listens now", "image": "in its image", "variable": "its PORT", "template": "its template", "known": "usual for it"}

// says is where a port comes from and how it is published, for a row or a completion.
func (p cliSuggestedPort) says() string {
	from := make([]string, 0, len(p.From)+1)
	for _, f := range p.From {
		from = append(from, or(portFrom[f], f))
	}
	if p.Loopback && len(from) > 0 {
		from[0] = "listens on 127.0.0.1 only"
	}
	if len(p.Published) > 0 {
		from = append(from, "published ("+strings.Join(p.Published, ", ")+")")
	}
	return strings.Join(from, ", ")
}

func (s *scope) suggestPorts(resID string) (raw json.RawMessage, v cliSuggestedPorts, err error) {
	if err = s.c.do(s.cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(resID)+"/ports/suggested", nil, nil, &raw); err == nil {
		err = json.Unmarshal(raw, &v)
	}
	return raw, v, err
}

// webPort is the port a new web domain of r goes to: given, when there is one,
// else what the server suggests. 0: none of its own, so it follows the service's PORT.
func (s *scope) webPort(r *viewRes, given int) int {
	if given > 0 {
		return given
	}
	_, v, err := s.suggestPorts(r.ID)
	if err != nil || v.Web == r.HTTPPort { // an older server, or nobody may look: as before
		return 0
	}
	if v.Web > 0 {
		for _, p := range v.Items {
			if p.Port == v.Web && p.Protocol == "tcp" {
				stderr.note("", fmt.Sprintf("It goes to port %d (%s). Another one: --port", v.Web, p.says()))
			}
		}
		return v.Web
	}
	var ports []string
	for _, p := range v.Items {
		if p.Protocol == "tcp" && !p.Loopback {
			ports = append(ports, strconv.Itoa(p.Port))
		}
	}
	if len(ports) > 1 {
		to := "no port yet"
		if r.HTTPPort > 0 {
			to = "its PORT, " + strconv.Itoa(r.HTTPPort)
		}
		stderr.note("", fmt.Sprintf("%s has several ports: %s. The domain goes to %s. Pick one with --port", r.Name, strings.Join(ports, ", "), to))
	}
	return 0
}

func portSuggestCommand() *cobra.Command {
	return &cobra.Command{
		Use: "suggest <service>", Short: "The ports a service could publish, and where each comes from",
		Long: `Lists the ports a service listens on now, and those its image, its PORT variable
and its template name, best first. Looking wakes nothing and runs nothing in it.
One that listens on 127.0.0.1 only reaches nobody outside: start the app on
0.0.0.0.`,
		Example: `  kild ports suggest web
  kild ports suggest web --json`,
		Args: cobra.ExactArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(args[0])
			if err != nil {
				return err
			}
			raw, v, err := s.suggestPorts(r.ID)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(raw)
			}
			if v.Reason != "" {
				stderr.note("", v.Reason)
			}
			if len(v.Items) == 0 {
				stdout.step("", gInfo, "No port of "+r.Name+" is known. Set PORT, add EXPOSE to its image, or start it")
				return nil
			}
			var cells [][]string
			for _, p := range v.Items {
				cells = append(cells, []string{strconv.Itoa(p.Port), strings.ToUpper(p.Protocol), p.says()})
			}
			table(stdout, []string{"PORT", "PROTOCOL", "WHERE FROM"}, cells)
			return nil
		}}
}

// completeServicePorts completes a --port with what the service suggests. named: the first argument is the service.
func completeServicePorts(named bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		name := ""
		if f := cmd.Flags().Lookup("service"); f != nil {
			name = f.Value.String()
		}
		if named && len(args) > 0 {
			name = args[0]
		}
		c := completionClient(cmd)
		if c == nil || name == "" {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		flagYes = true // nobody is there to be asked which one
		s, err := newScope(cmd)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		s.c = c // it waits less
		_, _, r, err := s.service(name)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		_, v, err := s.suggestPorts(r.ID)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var out []string
		for _, p := range v.Items {
			if p.Protocol == "tcp" {
				out = append(out, strconv.Itoa(p.Port)+"\t"+p.says())
			}
		}
		return out, cobra.ShellCompDirectiveNoFileComp
	}
}
