package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/gen/kild/agent/v1/agentv1connect"
)

// Client is the server's side of the agent protocol.
//
//	cl, _ := agent.Dial(socket, tokenFile)
//	info, _ := cl.Agent.GetInfo(ctx, connect.NewRequest(&agentv1.GetInfoRequest{}))
//	c := cl.Conn("container")
//	backend := containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL)
type Client struct {
	Agent agentv1connect.AgentServiceClient
	HTTP  *http.Client
}

// base is the URL every call is made against; the host part is ignored on a unix socket.
const base = "http://kild-agent"

// Dial prepares a client for the agent socket. It does not connect until the first call.
func Dial(socket, tokenFile string) (*Client, error) {
	tok, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read the agent token %s: %w. The server needs read access: add its user to the kild group (usermod -aG kild kild) and restart it", tokenFile, err)
	}
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true) // h2c with prior knowledge: bidi streams work through the agent
	var d net.Dialer
	tr := &http.Transport{Protocols: &protocols, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		c, err := d.DialContext(ctx, "unix", socket)
		if err != nil {
			return nil, fmt.Errorf("the kild agent is not reachable at %s (%w). Start it: systemctl start kild-agent; check: journalctl -u kild-agent", socket, err)
		}
		return c, nil
	}}
	hc := &http.Client{Transport: bearer{"Bearer " + strings.TrimSpace(string(tok)), tr}}
	return &Client{Agent: agentv1connect.NewAgentServiceClient(hc, base), HTTP: hc}, nil
}

// Conn reaches a host-side component instance by name ("container", "dir").
func (c *Client) Conn(name string) component.Conn {
	return component.Conn{HTTPClient: c.HTTP, BaseURL: base + "/components/" + name}
}

type bearer struct {
	auth string
	next http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", b.auth)
	return b.next.RoundTrip(r)
}
