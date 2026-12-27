package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	"github.com/lu2000luk/kild/gen/kild/agent/v1/agentv1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"

	"github.com/lu2000luk/kild/core/initsys"
)

// Client is the server's side of the agent protocol.
//
//	cl, _ := agent.Dial(socket, tokenFile)
//	info, _ := cl.Agent.GetInfo(ctx, connect.NewRequest(&agentv1.GetInfoRequest{}))
//	c := cl.Conn("container")
//	backend := containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL)
type Client struct {
	Agent agentv1connect.AgentServiceClient
	HTTP  connect.HTTPClient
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
			return nil, fmt.Errorf("the kild agent is not reachable at %s (%w). Start it: %s; check: %s", socket, err, initsys.Host().Hint("start", "kild-agent"), initsys.Host().Logs("kild-agent", 50))
		}
		return c, nil
	}}
	hc := &http.Client{Transport: bearer{"Bearer " + strings.TrimSpace(string(tok)), tr}}
	return Over(hc), nil
}

// Over is a client of the agent behind hc: the local socket's, or a node's
// connection (core/nodes), which needs no token.
func Over(hc connect.HTTPClient) *Client {
	hc = component.Whole(hc)
	return &Client{Agent: agentv1connect.NewAgentServiceClient(hc, base), HTTP: hc}
}

// Components lists the instances the agent runs, with their (redacted) config.
func (c *Client) Components(ctx context.Context) ([]*agentv1.ComponentInstance, error) {
	res, err := c.Agent.ListComponents(ctx, connect.NewRequest(&agentv1.ListComponentsRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Components, nil
}

// PutComponent reconfigures (or creates) the agent's instance called name; cfg is merged over the schema defaults.
func (c *Client) PutComponent(ctx context.Context, name, component string, cfg []byte) (*agentv1.ComponentInstance, error) {
	res, err := c.Agent.PutComponent(ctx, connect.NewRequest(&agentv1.PutComponentRequest{Name: name, Component: component, Config: cfg}))
	if err != nil {
		return nil, tooOld(component, err)
	}
	return res.Msg.Component, nil
}

// TestComponent runs "Test connection" of the agent's instance called name with a config that is not saved.
func (c *Client) TestComponent(ctx context.Context, name string, cfg []byte) (*componentv1.TestConfigResponse, error) {
	res, err := c.Agent.TestComponent(ctx, connect.NewRequest(&agentv1.TestComponentRequest{Name: name, Config: cfg}))
	if connect.CodeOf(err) == connect.CodeUnimplemented {
		return nil, fmt.Errorf("the kild agent is older than this server and cannot test a component. On this server, %s starts the new one; on another machine, run kild nodes update <its name>", initsys.Host().Hint("restart", "kild-agent"))
	}
	if err != nil {
		return nil, err
	}
	return res.Msg.Result, nil
}

// RegistryAuth is the Docker config JSON in an instance's registryAuth setting, "" when there is none.
func (c *Client) RegistryAuth(ctx context.Context, name string) (string, error) {
	res, err := c.Agent.GetRegistryAuth(ctx, connect.NewRequest(&agentv1.GetRegistryAuthRequest{Name: name}))
	if err != nil {
		return "", err
	}
	return res.Msg.DockerConfig, nil
}

// DeleteComponent stops and deletes the agent's instance called name (not a default one).
func (c *Client) DeleteComponent(ctx context.Context, name string) error {
	_, err := c.Agent.DeleteComponent(ctx, connect.NewRequest(&agentv1.DeleteComponentRequest{Name: name}))
	return err
}

// CheckRequirements asks the agent whether its host has what the host-side components need (D114).
func (c *Client) CheckRequirements(ctx context.Context, components []string, fresh bool) (*agentv1.CheckRequirementsResponse, error) {
	res, err := c.Agent.CheckRequirements(ctx, connect.NewRequest(&agentv1.CheckRequirementsRequest{Components: components, Fresh: fresh}))
	if err != nil {
		return nil, err
	}
	for _, r := range res.Msg.Components {
		if Runs(r.Component) && strings.Contains(r.Error, "is not a component the kild agent runs") {
			r.Error = tooOldText(r.Component)
		}
	}
	return res.Msg, nil
}

// Images lists the node's pulled images, with whether a workload uses each.
func (c *Client) Images(ctx context.Context) ([]*agentv1.Image, error) {
	res, err := c.Agent.ListImages(ctx, connect.NewRequest(&agentv1.ListImagesRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Images, nil
}

// PruneImages removes the images no workload uses that are older than minAge.
func (c *Client) PruneImages(ctx context.Context, minAge time.Duration, dryRun bool) (*agentv1.PruneImagesResponse, error) {
	res, err := c.Agent.PruneImages(ctx, connect.NewRequest(&agentv1.PruneImagesRequest{MinAgeMs: max(1, minAge.Milliseconds()), DryRun: dryRun}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// KeepImages tells the agent which images no prune takes (D373).
func (c *Client) KeepImages(ctx context.Context, refs []string) error {
	_, err := c.Agent.KeepImages(ctx, connect.NewRequest(&agentv1.KeepImagesRequest{Refs: refs}))
	return err
}

// RemoveImage removes one image no workload uses, from namespace as Images reports it ("": the agent's own).
func (c *Client) RemoveImage(ctx context.Context, ref, namespace string) error {
	_, err := c.Agent.RemoveImage(ctx, connect.NewRequest(&agentv1.RemoveImageRequest{Ref: ref, Namespace: namespace}))
	return err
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
