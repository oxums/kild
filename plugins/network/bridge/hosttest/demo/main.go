// Command demo is the net agent's end-to-end check on a Linux host (as root):
// net/bridge and n/caddy run for real, two workloads on one environment's
// bridge reach each other by `.internal` name, a workload in a second
// environment cannot reach them, Caddy serves one over https://<name>.localhost
// with its local CA, and the traffic counters report bytes A→B. Everything is
// removed at the end (and by hosttest/cleanup.sh if the demo is interrupted).
//
//	GOOS=linux GOARCH=amd64 go build -o bin/linux/net/demo ./plugins/network/bridge/hosttest/demo
//	wsl -d Ubuntu -u root -- sh plugins/network/bridge/hosttest/demo.sh
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
	"github.com/lu2000luk/kild/plugins/ingress/caddy"
	"github.com/lu2000luk/kild/plugins/network/bridge"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const (
	prefix    = "kild-net-"
	httpPort  = 18280
	httpsPort = 18243
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "serve" { // inside a workload namespace
		name := os.Args[2]
		_ = http.ListenAndServe(":8080", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, "hello from %s (%s)\n", name, strings.Repeat("x", 2000))
		}))
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "DEMO FAILED:", err)
		os.Exit(1)
	}
	fmt.Println("DEMO PASSED")
}

func serve(p *sdk.Plugin, cfg any) (string, func(), error) {
	raw, _ := json.Marshal(cfg)
	if err := p.Configure(context.Background(), raw); err != nil {
		return "", nil, err
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	return srv.URL, func() { srv.Close(); p.Close() }, nil
}

func step(format string, a ...any) { fmt.Printf("▸ "+format+"\n", a...) }

func sh(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}

func run() error {
	ctx := context.Background()
	state, _ := os.MkdirTemp("", "kild-net-demo-")
	defer func() { _ = os.RemoveAll(state) }()
	log := sdk.NewLogger(os.Stderr, "warn")

	nb, err := bridge.New(&sdk.Env{InstanceID: "demo-net", StateDir: filepath.Join(state, "net"), Logger: log})
	if err != nil {
		return err
	}
	_ = os.MkdirAll(filepath.Join(state, "net"), 0o700)
	netURL, stopNet, err := serve(nb, map[string]any{"namePrefix": prefix, "ipv4Pool": "10.98.0.0/16", "ipv6Prefix": "fd6b:696c:6400::/48",
		"mtu": 1500, "dnsTtlSeconds": 5, "dnsTimeoutMillis": 2000, "resolvConf": "/etc/resolv.conf", "egress": true, "counterSetSize": 65536,
		"limitBurstMillis": 100, "firewallPriority": -10, "commandTimeoutMillis": 15000, "minIntervalMillis": 250, "manageSysctls": false})
	if err != nil {
		return fmt.Errorf("net/bridge: %w", err)
	}
	defer stopNet()
	nc := networkv1connect.NewNetworkServiceClient(http.DefaultClient, netURL)

	ensure := func(id string) (*networkv1.Network, error) {
		res, err := nc.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: id, ProjectId: "demo", EnvironmentId: id, Ipv4: true}}))
		if err != nil {
			return nil, err
		}
		return res.Msg.Network, nil
	}
	defer func() {
		for _, id := range []string{"env-a", "env-b"} {
			_, _ = nc.DeleteNetwork(ctx, connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: id, Force: true}))
		}
	}()
	a, err := ensure("env-a")
	if err != nil {
		return err
	}
	b, err := ensure("env-b")
	if err != nil {
		return err
	}
	step("networks: env-a %s (dns %s), env-b %s", a.Ipv4Cidr, a.Dns, b.Ipv4Cidr)

	attach := func(netID, wl string, aliases ...string) (*networkv1.Attachment, error) {
		res, err := nc.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: netID, WorkloadId: wl, Aliases: aliases}))
		if err != nil {
			return nil, err
		}
		return res.Msg.Attachment, nil
	}
	api, err := attach("env-a", "wl-api", "api")
	if err != nil {
		return err
	}
	web, err := attach("env-a", "wl-web", "web")
	if err != nil {
		return err
	}
	other, err := attach("env-b", "wl-other", "other")
	if err != nil {
		return err
	}
	step("workloads: api %s, web %s (env-a), other %s (env-b)", api.Ipv4, web.Ipv4, other.Ipv4)

	self, _ := os.Executable()
	nsOf := func(at *networkv1.Attachment) string { return filepath.Base(at.NetnsPath) }
	for _, w := range []struct {
		at   *networkv1.Attachment
		name string
	}{{api, "api"}, {web, "web"}} {
		cmd := exec.Command("ip", "netns", "exec", nsOf(w.at), self, "serve", w.name)
		if err := cmd.Start(); err != nil {
			return err
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	}
	time.Sleep(500 * time.Millisecond)

	// 1. web → api by name, through the environment's resolver.
	out, err := sh("ip", "netns", "exec", nsOf(web), "getent", "hosts", "api.internal")
	if err != nil || !strings.Contains(out, api.Ipv4) {
		return fmt.Errorf("api.internal from web resolved to %q (%v), want %s", out, err, api.Ipv4)
	}
	step("web resolves api.internal → %s", strings.Fields(out)[0])
	for i := 0; i < 5; i++ {
		out, err = sh("ip", "netns", "exec", nsOf(web), "curl", "-sS", "-m", "5", "http://api.internal:8080/")
		if err != nil || !strings.HasPrefix(out, "hello from api") {
			return fmt.Errorf("web → http://api.internal:8080 failed: %v %q", err, out)
		}
	}
	step("web → http://api.internal:8080: %q ×5", out[:14])

	// 2. env-b cannot reach env-a, by name or by address.
	if out, err := sh("ip", "netns", "exec", nsOf(other), "getent", "hosts", "api.internal"); err == nil {
		return fmt.Errorf("api.internal resolves in env-b: %q", out)
	}
	if out, err := sh("ip", "netns", "exec", nsOf(other), "curl", "-sS", "-m", "3", "http://"+api.Ipv4+":8080/"); err == nil {
		return fmt.Errorf("env-b reached env-a at %s: %q", api.Ipv4, out)
	} else {
		step("env-b → %s:8080 refused: %s", api.Ipv4, strings.TrimSpace(out))
	}
	// …nor the host's own services.
	if out, err := sh("ip", "netns", "exec", nsOf(other), "curl", "-sS", "-m", "3", fmt.Sprintf("http://%s:%d/", b.GatewayIpv4, httpPort)); err == nil {
		return fmt.Errorf("a workload reached a host port: %q", out)
	}
	step("env-b → host port %d refused", httpPort)

	// 3. Caddy serves api over https://api-demo.localhost with its local CA.
	rt, err := caddy.New(&sdk.Env{InstanceID: "demo-caddy", StateDir: filepath.Join(state, "caddy"), Logger: log})
	if err != nil {
		return err
	}
	_ = os.MkdirAll(filepath.Join(state, "caddy"), 0o700)
	inURL, stopIn, err := serve(rt, map[string]any{"httpPort": httpPort, "httpsPort": httpsPort, "bindHost": "", "publicIssuer": "internal",
		"acmeCA": "", "internalSuffixes": []string{".localhost"}, "dialTimeoutMillis": 2000, "dnsCheckSeconds": 30, "statusIntervalMillis": 200,
		"accessLogBacklog": 100, "accessLogBatchMillis": 50, "logLevel": "WARN"})
	if err != nil {
		return fmt.Errorf("n/caddy: %w", err)
	}
	defer stopIn()
	ic := ingressv1connect.NewIngressServiceClient(http.DefaultClient, inURL)
	host := "api-demo.localhost"
	if _, err := ic.ApplyRoutes(ctx, connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: 1,
		HttpRoutes: []*ingressv1.HttpRoute{{Id: "api", Hosts: []string{host}, Endpoints: []*ingressv1.Endpoint{
			{Address: api.Ipv4 + ":8080", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, DeploymentId: "dep-demo", Replica: "0"}}}}}})); err != nil {
		return err
	}
	ready := false
	for i := 0; i < 100 && !ready; i++ {
		st, err := ic.GetStatus(ctx, connect.NewRequest(&ingressv1.GetStatusRequest{}))
		if err != nil {
			return err
		}
		ready = len(st.Msg.Statuses) == 1 && st.Msg.Statuses[0].State == ingressv1.RouteState_ROUTE_STATE_READY
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		return fmt.Errorf("route %s never became ready", host)
	}
	root := filepath.Join(state, "caddy", "caddy", "pki", "authorities", "local", "root.crt")
	out, err = sh("curl", "-sS", "-m", "5", "--cacert", root, "--resolve", fmt.Sprintf("%s:%d:127.0.0.1", host, httpsPort), fmt.Sprintf("https://%s:%d/", host, httpsPort))
	if err != nil || !strings.HasPrefix(out, "hello from api") {
		return fmt.Errorf("https://%s failed: %v %q", host, err, out)
	}
	step("curl --cacert <local CA> https://%s:%d → %q (certificate verified)", host, httpsPort, out[:14])
	logs, err := ic.AccessLogs(ctx, connect.NewRequest(&ingressv1.AccessLogsRequest{}))
	if err != nil {
		return err
	}
	for logs.Receive() {
		for _, e := range logs.Msg().Entries {
			step("access log: %s %s%s → %d, deployment %s, %dms", e.Method, e.Host, e.Path, e.Status, e.DeploymentId, e.DurationMs)
		}
	}

	// 4. Counters: bytes web → api (requests) and api → web (responses).
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stream, err := nc.WatchTraffic(tctx, connect.NewRequest(&networkv1.WatchTrafficRequest{NetworkId: "env-a"}))
	if err != nil {
		return err
	}
	if !stream.Receive() {
		return fmt.Errorf("no traffic sample: %v", stream.Err())
	}
	for _, w := range stream.Msg().Wires {
		step("wire %s → %s: %d bytes, %s → %s: %d bytes", w.A, w.B, w.AToBBytes, w.B, w.A, w.BToABytes)
		if w.A != "wl-api" || w.B != "wl-web" || w.AToBBytes < 5*2000 || w.BToABytes == 0 {
			return fmt.Errorf("traffic counters look wrong: %v", w)
		}
	}
	list, err := nc.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{NetworkId: "env-a"}))
	if err != nil {
		return err
	}
	for _, at := range list.Msg.Attachments {
		step("%s: rx %d bytes, tx %d bytes", at.WorkloadId, at.RxBytes, at.TxBytes)
	}
	return nil
}
