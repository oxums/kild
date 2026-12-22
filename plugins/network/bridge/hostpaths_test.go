package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// Edge cases of host paths (D341), each pinned below:
//
//   - restart: the holder's set, its devices and the newest keys come back; the
//     devices are not swept; a file from before host paths still loads
//   - a path shared with a workload is one device, and stays while either lists it
//   - new keys rebuild the device once, not on every call, also when a workload brings them
//   - two holders with different versions of one path: the newest wins, repeating
//     the older one changes nothing, and it is still so after a restart
//   - a path that cannot come up: the error, the set and devices as before, a retry works
//   - new keys that cannot come up: the old ones come back
//   - the state cannot be saved: the same, and nothing of the new set is left
//   - a gateway that is away at start does not take the network component down
//   - an unchanged set touches nothing on the host
//   - an empty set, also for an unknown holder
//   - a device that cannot be removed keeps its name to itself until it can
//   - changed table, mark and priority settings: old rules go before new ones are used
//   - a workload moving to another path: the rules change before the old path goes
//   - calls from many holders at once
//   - refused requests change nothing and never show a key
//   - `ip rule`: no duplicates after repeats or a changed priority, and a marked
//     packet never reaches the main table between two commands

// pathDP is memDP with a record of what happens to paths.
type pathDP struct {
	*memDP
	mu    sync.Mutex
	calls []string            // "up kild-t-g0", "down …", "link …", "rules"
	up    map[string]pathSpec // by device
	fail  func(call string, p pathSpec) error
}

func newPathDP() *pathDP { return &pathDP{memDP: newMem(), up: map[string]pathSpec{}} }

func (d *pathDP) record(call string, p pathSpec) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, call+" "+p.Dev)
	if d.fail != nil {
		if err := d.fail(call, p); err != nil {
			return err
		}
	}
	if call == "up" {
		d.up[p.Dev] = p
	} else {
		delete(d.up, p.Dev)
	}
	return nil
}

func (d *pathDP) ensurePath(ctx context.Context, p pathSpec) error {
	_ = d.memDP.ensurePath(ctx, p) // the link exists from the first step on, even when a later one fails
	return d.record("up", p)
}

func (d *pathDP) deletePath(ctx context.Context, p pathSpec) error {
	if err := d.record("down", p); err != nil {
		return err
	}
	return d.memDP.deletePath(ctx, p)
}

func (d *pathDP) deleteLink(ctx context.Context, name string) error {
	if strings.HasPrefix(name, "kild-t-g") {
		_ = d.record("link", pathSpec{Dev: name})
	}
	return d.memDP.deleteLink(ctx, name)
}

func (d *pathDP) applyRules(ctx context.Context, table, script string) error {
	d.mu.Lock()
	d.calls = append(d.calls, "rules")
	d.mu.Unlock()
	return d.memDP.applyRules(ctx, table, script)
}

// did returns the calls since the last did.
func (d *pathDP) did() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.calls
	d.calls = nil
	return c
}

func hostConfig(extra map[string]any) json.RawMessage {
	c := map[string]any{"namePrefix": "kild-t-", "ipv4Pool": "10.89.0.0/16", "ipv6Prefix": "fd6b:696c:6400::/48", "mtu": 1500,
		"dnsTimeoutMillis": 300, "egress": true, "counterSetSize": 1024, "dnsUpstreams": []string{"127.0.0.1:9"},
		"egressTableBase": 7300, "egressMarkBase": 19216, "egressRulePriority": 7300}
	for k, v := range extra {
		c[k] = v
	}
	raw, _ := json.Marshal(c)
	return raw
}

// hostNet starts the component on dp; a second one on the same dir is a restart.
func hostNet(t *testing.T, dp *pathDP, dir string) *network {
	t.Helper()
	n, err := newNetwork(&sdk.Env{Logger: sdk.NewLogger(&strings.Builder{}, "error"), StateDir: dir}, dp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.close)
	if err := n.configure(context.Background(), hostConfig(nil)); err != nil {
		t.Fatal(err)
	}
	return n
}

// gwPath is a path whose keys come from version v.
func gwPath(id string, v byte) *networkv1.EgressPath {
	return &networkv1.EgressPath{Id: id, Wireguard: &networkv1.WireGuardPath{PrivateKey: wgTestKey(v), PeerPublicKey: wgTestKey(v + 100),
		Endpoint: "198.51.100.9:51820", Address: "10.73.0.2/32"}}
}

func trySet(n *network, holder string, paths ...*networkv1.EgressPath) ([]string, error) {
	res, err := n.SetHostPaths(context.Background(), connect.NewRequest(&networkv1.SetHostPathsRequest{Holder: holder, Paths: paths}))
	if err != nil {
		return nil, err
	}
	var devs []string
	for i, p := range res.Msg.Paths {
		if p.Id != paths[i].Id {
			return nil, fmt.Errorf("answer %d is %s, want %s", i, p.Id, paths[i].Id)
		}
		devs = append(devs, p.Device)
	}
	return devs, nil
}

func mustSet(t *testing.T, n *network, holder string, paths ...*networkv1.EgressPath) []string {
	t.Helper()
	devs, err := trySet(n, holder, paths...)
	if err != nil {
		t.Fatalf("SetHostPaths(%s): %v", holder, err)
	}
	return devs
}

func attachPath(t *testing.T, n *network, workload string, p *networkv1.EgressPath) string {
	t.Helper()
	res, err := n.Attach(context.Background(), connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: workload, Egress: &networkv1.EgressPolicy{Path: p}}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.Attachment.Id
}

func detach(t *testing.T, n *network, id string) {
	t.Helper()
	if _, err := n.Detach(context.Background(), connect.NewRequest(&networkv1.DetachRequest{AttachmentId: id})); err != nil {
		t.Fatal(err)
	}
}

func wantCalls(t *testing.T, when string, got []string, want ...string) {
	t.Helper()
	got = slices.DeleteFunc(got, func(c string) bool { return c == "rules" })
	if !slices.Equal(got, want) {
		t.Errorf("%s: host calls %q, want %q", when, got, want)
	}
}

// runsVersion checks which keys a device runs with; 0: it is not up.
func (d *pathDP) runsVersion(t *testing.T, when, dev string, v byte) {
	t.Helper()
	p, up := d.up[dev]
	if v == 0 {
		if up || d.links[dev] {
			t.Errorf("%s: %s is still there", when, dev)
		}
		return
	}
	if !up || p.WG.PrivateKey != wgTestKey(v) {
		t.Errorf("%s: %s does not run version %d (up %v)", when, dev, v, up)
	}
}

func TestHostPathsRestart(t *testing.T) {
	dp, dir := newPathDP(), t.TempDir()
	n := hostNet(t, dp, dir)
	devs := mustSet(t, n, "f/wasm", gwPath("gw-2", 2), gwPath("gw-1", 1))
	if !slices.Equal(devs, []string{"kild-t-g1", "kild-t-g0"}) { // indexes go by id, answers by request
		t.Fatalf("devices %v", devs)
	}
	mustSet(t, n, "f/other", gwPath("gw-2", 3)) // newer keys for gw-2
	n.close()
	dp.did()

	n = hostNet(t, dp, dir)
	wantCalls(t, "restart", dp.did(), "up kild-t-g1", "up kild-t-g0") // brought up in place: no device removed
	dp.runsVersion(t, "restart", "kild-t-g0", 1)
	dp.runsVersion(t, "restart", "kild-t-g1", 3)
	if again := mustSet(t, n, "f/wasm", gwPath("gw-2", 2), gwPath("gw-1", 1)); !slices.Equal(again, devs) {
		t.Errorf("devices moved from %v to %v", devs, again)
	}
	wantCalls(t, "the same set after a restart", dp.did())
	mustSet(t, n, "f/wasm")
	mustSet(t, n, "f/other")
	n.close()
	n = hostNet(t, dp, dir)
	if len(n.hosts)+len(n.paths)+len(n.pathWG) != 0 || len(dp.up) != 0 {
		t.Errorf("left after emptying: holders %v, paths %v, up %v", n.hosts, n.paths, dp.up)
	}
}

func TestHostPathsOldStateFile(t *testing.T) {
	dp, dir := newPathDP(), t.TempDir()
	n := hostNet(t, dp, dir)
	ensureEnv(t, n, "env-a")
	attachPath(t, n, "api-1", gwPath("gw-1", 1))
	n.close()
	file := filepath.Join(dir, "bridge.json")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "hostPaths")
	delete(m, "pathConfigs")
	raw, _ = json.Marshal(m)
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	n = hostNet(t, dp, dir)
	dp.runsVersion(t, "an old file", "kild-t-g0", 1)
	if devs := mustSet(t, n, "f/wasm", gwPath("gw-1", 1)); devs[0] != "kild-t-g0" {
		t.Errorf("device %v", devs)
	}
}

func TestHostPathsSharedWithWorkload(t *testing.T) {
	dp := newPathDP()
	n := hostNet(t, dp, t.TempDir())
	ensureEnv(t, n, "env-a")
	att := attachPath(t, n, "api-1", gwPath("gw-1", 1))
	dp.did()
	dev := mustSet(t, n, "f/wasm", gwPath("gw-1", 1))[0]
	wantCalls(t, "a holder joins", dp.did())
	detach(t, n, att)
	wantCalls(t, "the workload leaves", dp.did())
	dp.runsVersion(t, "the workload leaves", dev, 1)

	att = attachPath(t, n, "api-2", gwPath("gw-1", 1))
	mustSet(t, n, "f/wasm")
	wantCalls(t, "the holder leaves", dp.did())
	dp.runsVersion(t, "the holder leaves", dev, 1)
	detach(t, n, att)
	wantCalls(t, "nobody is left", dp.did(), "down "+dev)
	dp.runsVersion(t, "nobody is left", dev, 0)
}

func TestHostPathsKeyRotation(t *testing.T) {
	dp := newPathDP()
	n := hostNet(t, dp, t.TempDir())
	ensureEnv(t, n, "env-a")
	att := attachPath(t, n, "api-1", gwPath("gw-1", 1))
	dev := mustSet(t, n, "f/wasm", gwPath("gw-1", 1))[0]
	dp.did()
	for range 3 {
		mustSet(t, n, "f/wasm", gwPath("gw-1", 2))
	}
	wantCalls(t, "a holder brings new keys", dp.did(), "link "+dev, "up "+dev)
	dp.runsVersion(t, "a holder brings new keys", dev, 2)
	for range 3 {
		attachPath(t, n, "api-1", gwPath("gw-1", 3))
		mustSet(t, n, "f/wasm", gwPath("gw-1", 2)) // not refreshed yet
	}
	wantCalls(t, "a workload brings newer keys", dp.did(), "link "+dev, "up "+dev)
	detach(t, n, att)
	mustSet(t, n, "f/wasm", gwPath("gw-1", 2))
	wantCalls(t, "the newest stays when its sender leaves", dp.did())
	dp.runsVersion(t, "the newest stays when its sender leaves", dev, 3)
}

func TestHostPathsTwoVersions(t *testing.T) {
	dp, dir := newPathDP(), t.TempDir()
	n := hostNet(t, dp, dir)
	dev := mustSet(t, n, "f/a", gwPath("gw-1", 1))[0]
	mustSet(t, n, "f/b", gwPath("gw-1", 2))
	dp.did()
	for range 3 {
		if a, b := mustSet(t, n, "f/a", gwPath("gw-1", 1))[0], mustSet(t, n, "f/b", gwPath("gw-1", 2))[0]; a != dev || b != dev {
			t.Fatalf("devices %s and %s, want %s", a, b, dev)
		}
	}
	wantCalls(t, "both repeat their version", dp.did())
	dp.runsVersion(t, "the newest wins", dev, 2)
	n.close()
	hostNet(t, dp, dir)
	dp.runsVersion(t, "the newest wins after a restart", dev, 2)
}

func TestHostPathsFailure(t *testing.T) {
	dp, dir := newPathDP(), t.TempDir()
	n := hostNet(t, dp, dir)
	dev := mustSet(t, n, "f/wasm", gwPath("gw-1", 1))[0]
	file := filepath.Join(dir, "bridge.json")
	saved, _ := os.ReadFile(file)
	unchanged := func(when string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "modprobe wireguard") || !strings.Contains(err.Error(), "f/wasm keeps") {
			t.Errorf("%s: %v", when, err)
		}
		dp.runsVersion(t, when, dev, 1)
		if len(dp.up) != 1 || len(n.paths) != 1 || len(n.pathWG) != 1 || len(n.hosts["f/wasm"]) != 1 {
			t.Errorf("%s: up %v, paths %v, holders %v", when, dp.up, n.paths, n.hosts)
		}
		if now, _ := os.ReadFile(file); string(now) != string(saved) {
			t.Errorf("%s: the state file changed", when)
		}
	}
	failOn := func(v byte) func(string, pathSpec) error {
		return func(call string, p pathSpec) error {
			if call == "up" && p.WG.PrivateKey == wgTestKey(v) {
				return errors.New("no module: run `modprobe wireguard`")
			}
			return nil
		}
	}

	dp.fail = failOn(2)
	_, err := trySet(n, "f/wasm", gwPath("gw-2", 2), gwPath("gw-1", 1))
	unchanged("a second path fails", err)
	if dp.links["kild-t-g1"] {
		t.Error("the failed path's device was left behind")
	}
	_, err = trySet(n, "f/wasm", gwPath("gw-2", 2)) // would drop gw-1
	unchanged("replacing the path fails", err)
	_, err = trySet(n, "f/wasm", gwPath("gw-1", 2))
	unchanged("new keys fail", err)

	dp.fail = nil
	mustSet(t, n, "f/wasm", gwPath("gw-1", 2))
	dp.runsVersion(t, "retried", dev, 2)

	// Neither the new keys nor the old ones come up: the next call mends it.
	dp.fail = func(call string, _ pathSpec) error {
		if call == "up" {
			return errors.New("no module: run `modprobe wireguard`")
		}
		return nil
	}
	if _, err := trySet(n, "f/wasm", gwPath("gw-1", 3)); err == nil {
		t.Fatal("no error while nothing comes up")
	}
	dp.fail = nil
	if got := mustSet(t, n, "f/wasm", gwPath("gw-1", 2)); got[0] != dev { // unchanged for the holder
		t.Errorf("device %v, want %s", got, dev)
	}
	dp.runsVersion(t, "mended by the old set", dev, 2)
}

func TestHostPathsCannotSave(t *testing.T) {
	dp, dir := newPathDP(), t.TempDir()
	n := hostNet(t, dp, dir)
	mustSet(t, n, "f/wasm", gwPath("gw-1", 1))
	good := n.env.StateDir
	n.env.StateDir = filepath.Join(dir, "gone")
	_, err := trySet(n, "f/wasm", gwPath("gw-2", 2))
	if err == nil || !strings.Contains(err.Error(), "save network state") {
		t.Fatalf("error %v", err)
	}
	dp.runsVersion(t, "not saved", "kild-t-g0", 1)
	dp.runsVersion(t, "not saved", "kild-t-g1", 0)
	n.env.StateDir = good
	mustSet(t, n, "f/wasm", gwPath("gw-2", 2))
	n.close()
	n = hostNet(t, dp, dir)
	if got := mustSet(t, n, "f/wasm", gwPath("gw-2", 2)); got[0] != "kild-t-g1" {
		t.Errorf("the retry was not saved: device %v", got)
	}
}

func TestHostPathsGatewayAwayAtStart(t *testing.T) {
	dp, dir := newPathDP(), t.TempDir()
	n := hostNet(t, dp, dir)
	ensureEnv(t, n, "env-a")
	dev := mustSet(t, n, "f/wasm", gwPath("gw-1", 1))[0]
	n.close()
	dp.fail = func(call string, _ pathSpec) error {
		if call == "up" {
			return errors.New("name resolution")
		}
		return nil
	}
	n = hostNet(t, dp, dir) // fails the test when configure fails
	dp.did()
	if att := attachPath(t, n, "api-1", nil); att == "" {
		t.Error("no attachment")
	}
	wantCalls(t, "a workload without the path", dp.did()) // does not wait for the gateway
	if _, err := trySet(n, "f/wasm", gwPath("gw-1", 1)); err == nil {
		t.Error("the holder is not told that its path is down")
	}
	dp.fail = nil
	if got := mustSet(t, n, "f/wasm", gwPath("gw-1", 1)); got[0] != dev {
		t.Errorf("device %v, want %s", got, dev)
	}
	dp.runsVersion(t, "the gateway is back", dev, 1)
}

func TestHostPathsUnchangedAndEmpty(t *testing.T) {
	dp := newPathDP()
	n := hostNet(t, dp, t.TempDir())
	if devs := mustSet(t, n, "f/unknown"); len(devs) != 0 {
		t.Errorf("an empty set answers %v", devs)
	}
	p := gwPath("gw-1", 1)
	devs := mustSet(t, n, "f/wasm", p, gwPath("gw-2", 2), p) // the same entry twice is one path
	if !slices.Equal(devs, []string{"kild-t-g0", "kild-t-g1", "kild-t-g0"}) {
		t.Errorf("devices %v", devs)
	}
	dp.did()
	mustSet(t, n, "f/wasm", p, gwPath("gw-2", 2), p)
	mustSet(t, n, "f/wasm", gwPath("gw-2", 2), p)
	if c := dp.did(); len(c) != 0 {
		t.Errorf("an unchanged set called the host: %q", c)
	}
	mustSet(t, n, "f/wasm", p)
	wantCalls(t, "one path less", dp.did(), "down kild-t-g1")
	mustSet(t, n, "f/wasm")
	wantCalls(t, "an empty set", dp.did(), "down kild-t-g0")
}

func TestHostPathsDeviceThatStays(t *testing.T) {
	dp := newPathDP()
	n := hostNet(t, dp, t.TempDir())
	mustSet(t, n, "f/wasm", gwPath("gw-1", 1))
	dp.fail = func(call string, _ pathSpec) error {
		if call == "down" {
			return errors.New("busy")
		}
		return nil
	}
	if got := mustSet(t, n, "f/wasm", gwPath("gw-2", 2)); got[0] != "kild-t-g1" {
		t.Errorf("gw-2 is on %v: gw-1's device was not removed", got)
	}
	if got := mustSet(t, n, "f/wasm", gwPath("gw-3", 3)); got[0] != "kild-t-g2" {
		t.Errorf("gw-3 is on %v: neither old device was removed", got)
	}
	dp.fail = nil
	mustSet(t, n, "f/wasm", gwPath("gw-3", 3))
	if len(dp.up) != 1 || len(n.paths) != 1 {
		t.Errorf("not tried again: up %v, paths %v", dp.up, n.paths)
	}
}

func TestHostPathsChangedSettings(t *testing.T) {
	dp := newPathDP()
	n := hostNet(t, dp, t.TempDir())
	ensureEnv(t, n, "env-a")
	attachPath(t, n, "api-1", gwPath("gw-1", 1))
	mustSet(t, n, "f/wasm", gwPath("gw-1", 1), gwPath("gw-2", 2))
	dp.did()
	if err := n.configure(context.Background(), hostConfig(map[string]any{"egressTableBase": 7301, "egressMarkBase": 19217, "egressRulePriority": 7000})); err != nil {
		t.Fatal(err)
	}
	c := slices.DeleteFunc(dp.did(), func(c string) bool { return c == "rules" })
	if len(c) != 4 || !strings.HasPrefix(c[0], "down") || !strings.HasPrefix(c[1], "down") || c[2] != "up kild-t-g0" || c[3] != "up kild-t-g1" {
		t.Errorf("host calls %q, want both old ones down before a new one is up", c)
	}
	if p := dp.up["kild-t-g1"]; p.Table != 7302 || p.Mark != 19218 || p.Priority != 7000 {
		t.Errorf("gw-2 runs with %+v", p)
	}
	if !strings.Contains(dp.script, "meta mark set 19217") {
		t.Error("workloads are not marked with the new number")
	}
}

func TestWorkloadMovesToAnotherPath(t *testing.T) {
	dp := newPathDP()
	n := hostNet(t, dp, t.TempDir())
	ensureEnv(t, n, "env-a")
	attachPath(t, n, "api-1", gwPath("gw-1", 1))
	dp.did()
	attachPath(t, n, "api-1", gwPath("gw-2", 2))
	if c := dp.did(); !slices.Equal(c, []string{"up kild-t-g1", "rules", "down kild-t-g0"}) {
		t.Errorf("host calls %q: packets marked for gw-1 would leave through the host once it is gone", c)
	}
}

func TestHostPathsConcurrent(t *testing.T) {
	dp := newPathDP()
	n := hostNet(t, dp, t.TempDir())
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			holder, own := fmt.Sprintf("f/%d", i), gwPath(fmt.Sprintf("gw-%d", i), byte(i+10))
			for range 10 {
				devs, err := trySet(n, holder, gwPath("gw-shared", 1), own)
				if err != nil || devs[0] == devs[1] {
					t.Errorf("%s: devices %v, %v", holder, devs, err)
				}
				if _, err := trySet(n, holder, own); err != nil {
					t.Errorf("%s: %v", holder, err)
				}
			}
			if _, err := trySet(n, holder); err != nil {
				t.Errorf("%s: %v", holder, err)
			}
		})
	}
	wg.Wait()
	if len(dp.up)+len(n.paths)+len(n.hosts)+len(n.pathWG) != 0 {
		t.Errorf("left behind: up %v, paths %v, holders %v", dp.up, n.paths, n.hosts)
	}
}

func TestHostPathsRefused(t *testing.T) {
	dp := newPathDP()
	n := hostNet(t, dp, t.TempDir())
	mustSet(t, n, "f/wasm", gwPath("gw-1", 1))
	dp.did()
	with := func(f func(*networkv1.EgressPath)) *networkv1.EgressPath {
		p := gwPath("gw-1", 1)
		f(p)
		return p
	}
	secret := "c2VjcmV0"
	for _, c := range []struct {
		holder string
		path   *networkv1.EgressPath
		want   string // the field and part of the fix
	}{
		{"", gwPath("gw-1", 1), "/holder"},
		{"f/wasm", with(func(p *networkv1.EgressPath) { p.Id = "" }), "/paths/1/id"},
		{"f/wasm", &networkv1.EgressPath{Id: "ts", RedirectTcpPort: 7800}, "/paths/1/redirectTcpPort: path \"ts\" is an l7 path"},
		{"f/wasm", with(func(p *networkv1.EgressPath) { p.RedirectTcpPort = 7800 }), "egress.instance"},
		{"f/wasm", &networkv1.EgressPath{Id: "x"}, "/paths/1/wireguard"},
		{"f/wasm", with(func(p *networkv1.EgressPath) { p.Wireguard.PrivateKey = secret }), "/paths/1/wireguard/privateKey"},
		{"f/wasm", with(func(p *networkv1.EgressPath) { p.Wireguard.PresharedKey = secret }), "/paths/1/wireguard/presharedKey"},
		{"f/wasm", with(func(p *networkv1.EgressPath) { p.Wireguard.PeerPublicKey = "" }), "Gateway public key"},
		{"f/wasm", with(func(p *networkv1.EgressPath) { p.Wireguard.Endpoint = "gw.example.com" }), "Gateway address"},
		{"f/wasm", with(func(p *networkv1.EgressPath) { p.Wireguard.Endpoint = "gw.example.com:0" }), "Gateway address"},
		{"f/wasm", with(func(p *networkv1.EgressPath) { p.Wireguard.Address = "10.73.0.2" }), "/paths/1/wireguard/address"},
		{"f/wasm", gwPath("gw-1", 2), "listed twice"},
	} {
		_, err := trySet(n, c.holder, gwPath("gw-1", 1), c.path)
		if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), c.want) {
			t.Errorf("want InvalidArgument with %q, got %v", c.want, err)
		}
		if err != nil && (strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), wgTestKey(1))) {
			t.Errorf("the error shows a key: %v", err)
		}
	}
	if c := dp.did(); len(c) != 0 || len(n.hosts["f/wasm"]) != 1 {
		t.Errorf("a refused request changed something: %q, %v", c, n.hosts)
	}
	n.broken = errNoWG
	if _, err := trySet(n, "f/wasm"); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("while the component is broken: %v, want Unavailable", err)
	}
	n.broken = nil
}

// ipRules plays the kernel's rule list (net/core/fib_rules.c): add refuses an
// exact duplicate and goes behind equal priorities, del removes the first match.
type ipRules []ipRule

type ipRule struct{ sel, action, prio string }

func parseRule(args []string) (r ipRule) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "fwmark", "oif":
			r.sel = args[i] + " " + args[i+1]
			i++
		case "lookup":
			r.action = args[i+1]
			i++
		case "unreachable":
			r.action = args[i]
		case "priority":
			r.prio = args[i+1]
			i++
		}
	}
	return r
}

func (l *ipRules) add(t *testing.T, r ipRule) {
	t.Helper()
	if slices.Contains(*l, r) {
		t.Fatalf("`ip rule add` of %v: File exists", r)
	}
	i := 0
	for i < len(*l) && (*l)[i].prio <= r.prio { // four digits each: text order is number order
		i++
	}
	*l = slices.Insert(*l, i, r)
}

func (l *ipRules) del(r ipRule) bool {
	i := slices.IndexFunc(*l, func(x ipRule) bool {
		return x.sel == r.sel && (r.action == "" || x.action == r.action) && (r.prio == "" || x.prio == r.prio)
	})
	if i < 0 {
		return false
	}
	*l = slices.Delete(*l, i, i+1)
	return true
}

// marked says where a packet with the mark goes, given the tables that have a route.
func (l ipRules) marked(mark string, routed map[string]bool) string {
	for _, r := range l {
		if r.sel == "fwmark "+mark && (r.action == "unreachable" || routed[r.action]) {
			return r.action
		}
	}
	return "main"
}

func TestPathRules(t *testing.T) {
	p := pathSpec{Dev: "kild-t-g0", Table: 7300, Mark: 19216, Priority: 7300}
	var l ipRules
	apply := func(when string, p pathSpec, watch bool) {
		t.Helper()
		check := func() {
			t.Helper()
			if watch && l.marked("19216", map[string]bool{"7300": true}) == "main" {
				t.Fatalf("%s: a marked packet reaches the main table with %v", when, l)
			}
		}
		for _, s := range pathRules(p, "-4") {
			if s[0] != "-4" || s[1] != "rule" {
				t.Fatalf("command %q", s)
			}
			if s[2] == "add" {
				l.add(t, parseRule(s[3:]))
				check()
				continue
			}
			for l.del(parseRule(s[3:])) {
				check()
			}
		}
		if got := l.marked("19216", nil); got != "unreachable" { // the device is gone, or being replaced
			t.Errorf("%s: without the device a marked packet goes to %s, with %v", when, got, l)
		}
	}
	apply("first", p, false)
	want := slices.Clone(l)
	if len(want) != 3 || !slices.Contains(want, ipRule{"oif kild-t-g0", "7300", "7300"}) {
		t.Fatalf("rules %v", want)
	}
	apply("again", p, true)
	if !slices.Equal(l, want) {
		t.Errorf("a second run left %v, want %v", l, want)
	}
	moved := p
	moved.Priority = 7000
	apply("another priority", moved, true) // as after a restart: nobody remembers 7300
	if len(l) != 3 || slices.ContainsFunc(l, func(r ipRule) bool { return r.prio > "7001" }) {
		t.Errorf("rules left at the old priority: %v", l)
	}
	apply("and back", p, true)
	if !slices.Equal(l, want) {
		t.Errorf("back at 7300: %v, want %v", l, want)
	}
	// deletePath runs only the dels.
	for _, s := range pathRules(p, "-4") {
		for s[2] == "del" && l.del(parseRule(s[3:])) {
		}
	}
	if len(l) != 0 {
		t.Errorf("rules left after the path went: %v", l)
	}
}
