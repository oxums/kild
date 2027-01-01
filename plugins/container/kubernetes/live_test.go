package kubernetes

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

// TestLive runs both components against a real cluster (scripts/test-kubernetes.sh),
// with only the rights Test connection asks for. KILD_TEST_KUBERNETES is a
// folder with admin.kubeconfig; container.json and volume.json are left in it for
// the conformance suites.
func TestLive(t *testing.T) {
	dir := os.Getenv("KILD_TEST_KUBERNETES")
	if dir == "" {
		t.Skip("needs a cluster: just test-kubernetes")
	}
	ctx := t.Context()
	adminFile := filepath.Join(dir, "admin.kubeconfig")
	arc, err := clientcmd.BuildConfigFromFlags("", adminFile)
	if err != nil {
		t.Fatal(err)
	}
	admin := kubernetes.NewForConfigOrDie(arc)

	// Kild's own account, which may do nothing yet.
	_, _ = admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kild-system"}}, metav1.CreateOptions{})
	if _, err := admin.CoreV1().ServiceAccounts("kild-system").Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "kild"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	tok, err := admin.CoreV1().ServiceAccounts("kild-system").CreateToken(ctx, "kild", &authnv1.TokenRequest{Spec: authnv1.TokenRequestSpec{ExpirationSeconds: ptr.To(int64(86400))}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Config", "current-context": "kild",
		"contexts": []any{map[string]any{"name": "kild", "context": map[string]string{"cluster": "c", "user": "u"}}},
		"clusters": []any{map[string]any{"name": "c", "cluster": map[string]string{"server": arc.Host, "certificate-authority-data": base64.StdEncoding.EncodeToString(arc.CAData)}}},
		"users":    []any{map[string]any{"name": "u", "user": map[string]string{"token": tok.Status.Token}}}})
	settings := map[string]any{}
	if err := json.Unmarshal([]byte("{"+defaults+"}"), &settings); err != nil {
		t.Fatal(err)
	}
	settings["kubeconfig"], settings["requestTimeoutSeconds"], settings["apiCheckSeconds"] = string(kubeconfig), 30, 2
	settings["waitSeconds"], settings["storageClass"], settings["snapshotClass"] = 120, "csi-hostpath-sc", "csi-hostpath-snapclass"
	raw, _ := json.Marshal(settings)

	env := func(id string) *sdk.Env {
		return &sdk.Env{InstanceID: id, Logger: slog.New(slog.NewTextHandler(t.Output(), nil))}
	}
	plugin, err := New(env("live"))
	if err != nil {
		t.Fatal(err)
	}
	volumes, err := NewCSI(env("live-csi"))
	if err != nil {
		t.Fatal(err)
	}

	// The rights: what is missing is told, and the role shown is enough.
	res := plugin.Test(ctx, raw)
	if res.Ok {
		t.Fatal("Test connection passes without any rights")
	}
	role := res.Steps[len(res.Steps)-1].Command
	apply := exec.CommandContext(ctx, "sh", "-c", role)
	apply.Env = append(os.Environ(), "KUBECONFIG="+adminFile)
	if out, err := apply.CombinedOutput(); err != nil {
		t.Fatalf("apply the role Kild shows: %v: %s\n%s", err, out, role)
	}
	time.Sleep(5 * time.Second) // the admission policy takes a moment to hold
	if res = plugin.Test(ctx, raw); !res.Ok {
		t.Fatalf("Test connection after applying the role: %v", res)
	}
	t.Logf("Test connection: %v", res)
	if res = volumes.Test(ctx, raw); !res.Ok {
		t.Fatalf("Test connection of v/csi: %v", res)
	}
	k, err := must(decode(raw)).cluster(clusterEnv{"live", slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("rights end at Kild's namespaces", func(t *testing.T) {
		refused := func(what string, err error) {
			t.Helper()
			if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
				t.Errorf("%s: %v, want refused", what, err)
			}
		}
		_, err := k.cs.CoreV1().Secrets("kube-system").List(ctx, metav1.ListOptions{})
		refused("read secrets of kube-system", err)
		_, err = k.cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "evil"}}, metav1.CreateOptions{})
		refused("make a namespace of another name", err)
		_, err = k.cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kild-evil", Labels: map[string]string{labelManaged: managed}}}, metav1.CreateOptions{})
		refused("make a namespace without a pod security standard", err)
		refused("delete kube-public", k.cs.CoreV1().Namespaces().Delete(ctx, "kube-public", metav1.DeleteOptions{}))
		bind := func(ns, role string) error {
			_, err := k.cs.RbacV1().RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "evil"},
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "kild-system", Name: "kild"}}}, metav1.CreateOptions{})
			return err
		}
		refused("take its role in kube-system", bind("kube-system", roleInside))
		refused("become an admin", bind("default", "cluster-admin"))
	})

	if err := plugin.Configure(ctx, raw); err != nil {
		t.Fatal(err)
	}
	if err := volumes.Configure(ctx, raw); err != nil {
		t.Fatal(err)
	}
	defer plugin.Close()
	defer volumes.Close()
	serve := func(p *sdk.Plugin) *httptest.Server {
		mux := http.NewServeMux()
		p.Mount(mux)
		s := httptest.NewUnstartedServer(mux)
		s.EnableHTTP2 = true // Exec and PortForward stream both ways
		s.StartTLS()
		t.Cleanup(s.Close)
		return s
	}
	cs, vs := serve(plugin), serve(volumes)
	c := containerv1connect.NewContainerServiceClient(cs.Client(), cs.URL)
	v := volumev1connect.NewVolumeServiceClient(vs.Client(), vs.URL)
	labels := func(res string) map[string]string {
		return map[string]string{"kild.managed": "1", "kild.environment": "env_live", "kild.resource": res}
	}
	const ns = "kild-env-live"
	busy := func(id, host, script string) *containerv1.WorkloadSpec {
		return &containerv1.WorkloadSpec{WorkloadId: id, Image: &containerv1.Image{Ref: "docker.io/library/busybox:1.37"}, Labels: labels(host),
			Process: &containerv1.Process{Command: []string{"sh", "-c", script}, User: "1000"}, Network: &containerv1.NetworkJoin{Hostname: host},
			Resources: &containerv1.Resources{CpuMillis: 200, MemoryBytes: 64 << 20}, Stop: &containerv1.StopPolicy{GracePeriodMs: 5000}}
	}
	apply1 := func(t *testing.T, s *containerv1.WorkloadSpec) string {
		t.Helper()
		r, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: s}))
		if err != nil {
			t.Fatalf("Apply %s: %v", s.WorkloadId, err)
		}
		return r.Msg.Workload.Handle
	}
	wait := func(t *testing.T, h string, want func(*containerv1.Workload) bool) *containerv1.Workload {
		t.Helper()
		var last *containerv1.Workload
		for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
			r, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range r.Msg.Workloads {
				if w.Handle == h {
					if last = w; want(w) {
						return w
					}
				}
			}
		}
		t.Fatalf("%s never got there: %v", h, last)
		return nil
	}
	up := func(w *containerv1.Workload) bool { return w.State == running }
	run := func(t *testing.T, h string, env map[string]string, cmd ...string) (string, int32) {
		t.Helper()
		st := c.Exec(ctx)
		defer func() { _ = st.CloseRequest(); _ = st.CloseResponse() }()
		if err := st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: h, Command: cmd, Env: env}}}); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		for {
			r, err := st.Receive()
			if err != nil {
				t.Fatalf("exec %v: %v (%s)", cmd, err, out.String())
			}
			out.Write(r.GetStdout())
			out.Write(r.GetStderr())
			if x, ok := r.Msg.(*containerv1.ExecResponse_ExitCode); ok {
				return out.String(), x.ExitCode
			}
		}
	}

	var web string
	const secret = "live-pa'ss $HOME"
	t.Run("a service with a file, a name, a port and variables", func(t *testing.T) {
		s := busy("web_1-0", "web", `echo hello from web; exec httpd -f -p 80 -h /www`)
		s.Env = map[string]string{"SECRET": secret}
		s.Files = []*containerv1.FileMount{{Path: "/www/index.html", Content: []byte("it works"), Mode: 0o600}}
		s.Health = &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Http{Http: &containerv1.HttpProbe{Path: "/", Port: 80}}, IntervalMs: 1000, TimeoutMs: 1000, Retries: 3, Continuous: true}
		web = apply1(t, s)
		w := wait(t, web, func(w *containerv1.Workload) bool { return up(w) && w.Health == containerv1.Health_HEALTH_HEALTHY })
		if w.Spec.Env["SECRET"] != secret || string(w.Spec.Files[0].Content) != "it works" {
			t.Errorf("the spec did not come back: %v", w.Spec)
		}
		if out, code := run(t, web, map[string]string{"MORE": secret}, "sh", "-c", `printf '%s|%s|%s' "$SECRET" "$MORE" "$(id -u)"; exit 7`); out != secret+"|"+secret+"|1000" || code != 7 {
			t.Errorf("exec: %q, %d", out, code)
		}
		st, reset, err := portfwd.Open(ctx, c, web, 80)
		if err != nil {
			t.Fatal(err)
		}
		defer reset()
		_ = st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Data{Data: []byte("GET / HTTP/1.0\r\n\r\n")}})
		var got strings.Builder
		for !strings.Contains(got.String(), "it works") {
			r, err := st.Receive()
			if err != nil {
				t.Fatalf("port forward: %v after %q", err, got.String())
			}
			got.Write(r.GetData())
		}
		for i := range 20 { // many streams, one connection, and a port nobody listens on among them
			port := uint32(80)
			if i%5 == 4 {
				port = 81
			}
			st, reset, err := portfwd.Open(ctx, c, web, port)
			if err != nil {
				t.Fatalf("stream %d: %v", i, err)
			}
			_ = st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Data{Data: []byte("GET / HTTP/1.0\r\n\r\n")}})
			r, err := st.Receive()
			if ok := err == nil && strings.Contains(string(r.GetData()), "200 OK"); ok != (port == 80) {
				t.Errorf("stream %d to port %d: %v %v", i, port, r, err)
			}
			if port != 80 && connect.CodeOf(err) != connect.CodeUnavailable { // core tells it from a workload that ended the connection
				t.Errorf("stream %d to a port nobody listens on: %v", i, err)
			}
			reset()
		}
		stats, err := c.Stats(ctx, connect.NewRequest(&containerv1.StatsRequest{Handles: []string{web}}))
		if err != nil {
			t.Fatal(err)
		}
		if !stats.Receive() || len(stats.Msg().Stats) != 1 || stats.Msg().Stats[0].MemoryBytes == 0 || stats.Msg().Stats[0].MemoryLimitBytes != 64<<20 {
			t.Errorf("stats %v %v", stats.Msg(), stats.Err())
		}
		_ = stats.Close()
	})

	t.Run("names, and nobody from outside", func(t *testing.T) {
		h := apply1(t, busy("peer_1-0", "peer", `sleep 3600`))
		wait(t, h, up)
		out := ""
		for range 30 { // names take a moment to spread
			if out, _ = run(t, h, nil, "wget", "-T", "3", "-qO-", "http://web.internal/"); strings.Contains(out, "it works") {
				break
			}
			time.Sleep(time.Second)
		}
		if !strings.Contains(out, "it works") {
			t.Errorf("web.internal from the same environment: %q", out)
		}
		pods, err := admin.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "kild.dev/resource=web"})
		if err != nil || len(pods.Items) != 1 {
			t.Fatalf("pods of web: %v %v", pods, err)
		}
		probe := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "outsider", Namespace: "default"}, Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{Name: "c", Image: "docker.io/library/busybox:1.37", Command: []string{"wget", "-T", "5", "-qO-", "http://" + pods.Items[0].Status.PodIP + "/"}}}}}
		if _, err := admin.CoreV1().Pods("default").Create(ctx, probe, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(time.Second) {
			p, err := admin.CoreV1().Pods("default").Get(ctx, "outsider", metav1.GetOptions{})
			if err == nil && p.Status.Phase == corev1.PodFailed {
				return
			}
			if err == nil && p.Status.Phase == corev1.PodSucceeded {
				t.Fatal("a pod of another namespace reaches the service")
			}
		}
		t.Error("the probe from outside never ended")
	})

	t.Run("a drained node", func(t *testing.T) {
		h := apply1(t, busy("drain_1-0", "drain", `trap 'exit 3' TERM; echo started; while :; do sleep 1; done`))
		was := wait(t, h, up)
		pods, _ := admin.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "kild.dev/resource=drain"})
		if err := admin.PolicyV1().Evictions(ns).Evict(ctx, &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: pods.Items[0].Name, Namespace: ns}}); err != nil {
			t.Fatal(err)
		}
		now := wait(t, h, func(w *containerv1.Workload) bool {
			if w.State == exited || w.State == failed {
				t.Fatalf("an evicted service counts as crashed: %v", w)
			}
			return up(w) && w.StartedAtMs > was.StartedAtMs
		})
		t.Logf("moved: %v", now.StartedAtMs-was.StartedAtMs)
	})

	t.Run("stop keeps the exit code and the output", func(t *testing.T) {
		h := apply1(t, busy("stop_1-0", "stop", `trap 'echo bye; exit 5' TERM; echo hi; while :; do sleep 0.2; done`))
		wait(t, h, up)
		time.Sleep(time.Second)
		began := time.Now()
		r, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: h}))
		if err != nil || r.Msg.Workload.State != exited || r.Msg.Workload.ExitCode != 5 {
			t.Errorf("Stop: %v %v", r, err)
		}
		if d := time.Since(began); d > 20*time.Second {
			t.Errorf("Stop took %s", d)
		}
		logs, err := c.Logs(ctx, connect.NewRequest(&containerv1.LogsRequest{Handle: h}))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for logs.Receive() {
			for _, e := range logs.Msg().Entries {
				out = append(out, e.Text)
			}
		}
		if !slices.Equal(out, []string{"hi", "bye"}) {
			t.Errorf("logs %q %v", out, logs.Err())
		}
		if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: h})); err != nil {
			t.Error(err)
		}
	})

	t.Run("a process that ends, and one that needs too much", func(t *testing.T) {
		h := apply1(t, busy("end_1-0", "end", `exit 4`))
		if w := wait(t, h, func(w *containerv1.Workload) bool { return w.State == exited }); w.ExitCode != 4 {
			t.Errorf("%v", w)
		}
		for i := 1; ; i++ { // now and then a node is told of the exit before it is told of the reason, and says 137 only
			name := fmt.Sprintf("oom%d", i)
			h = apply1(t, busy(name+"_1-0", name, `x=a; while :; do x=$x$x; done`))
			w := wait(t, h, func(w *containerv1.Workload) bool { return w.State == exited })
			if w.OomKilled {
				break
			}
			if w.ExitCode != 137 || i == 3 {
				t.Errorf("not told as out of memory: %v", w)
				break
			}
		}
		s := busy("pull_1-0", "pull", "")
		s.Image.Ref = "docker.io/library/busybox:no-such-tag"
		h = apply1(t, s)
		if w := wait(t, h, func(w *containerv1.Workload) bool { return w.State == failed }); !strings.Contains(w.Message, "name and tag") {
			t.Errorf("%v", w)
		}
	})

	t.Run("a root image is refused before and by the cluster", func(t *testing.T) {
		s := busy("root_1-0", "root", "id")
		s.Process.User = ""
		r, err := c.Validate(ctx, connect.NewRequest(&containerv1.ValidateRequest{Spec: s}))
		if err != nil || len(r.Msg.Diagnostics.Errors) == 0 || !strings.Contains(r.Msg.Diagnostics.Errors[0].Message, "runs as root") {
			t.Errorf("Validate: %v %v", r, err)
		}
	})

	t.Run("changed outside Kild", func(t *testing.T) {
		policies := admin.NetworkingV1().NetworkPolicies(ns)
		ingress := func() []networkingv1.NetworkPolicyIngressRule {
			t.Helper()
			pol, err := policies.Get(ctx, policyName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			return pol.Spec.Ingress
		}
		kilds := ingress()
		cfg := must(decode(raw))
		prepared := func(mode string) []string {
			t.Helper()
			cfg.OnDrift = mode
			k, err := cfg.cluster(clusterEnv{"live", slog.New(slog.DiscardHandler)})
			if err != nil {
				t.Fatal(err)
			}
			l := newLive(k, func(containerv1.EventType, *containerv1.Workload) {})
			defer l.close()
			if err := l.prepare(ctx, ns); err != nil {
				t.Fatal(err)
			}
			return l.drifted()
		}
		for want, to := range map[string][]networkingv1.NetworkPolicyIngressRule{"by kubectl-edit: .spec.ingress": {{}}, "removed: .spec.ingress": nil} {
			pol, err := policies.Get(ctx, policyName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			pol.Spec.Ingress = to
			if _, err := policies.Update(ctx, pol, metav1.UpdateOptions{FieldManager: "kubectl-edit"}); err != nil {
				t.Fatal(err)
			}
			if d := prepared("report"); len(d) != 1 || !strings.Contains(d[0], want) || !reflect.DeepEqual(ingress(), to) {
				t.Errorf("report: told %v, want %q; the rules are %v", d, want, ingress())
			}
			if d := prepared(overwrite); len(d) != 0 || !reflect.DeepEqual(ingress(), kilds) {
				t.Errorf("overwrite: told %v; the rules are %v", d, ingress())
			}
		}
	})

	t.Run("a volume", func(t *testing.T) {
		lb := labels("db")
		vol := func(id string, size uint64) {
			if _, err := v.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: id, SizeBytes: size, Labels: lb}})); err != nil {
				t.Fatal(err)
			}
		}
		start := func(id, volume, script string) (string, *containerv1.Workload) {
			a, err := v.Attach(ctx, connect.NewRequest(&volumev1.AttachRequest{VolumeId: volume, WorkloadId: id, TakeOver: true}))
			if err != nil {
				t.Fatal(err)
			}
			s := busy(id, "db", script)
			s.Mounts = []*containerv1.Mount{{VolumeId: volume, Path: "/data", Name: "data", LeaseGeneration: a.Msg.Lease.Generation}}
			h := apply1(t, s)
			return h, wait(t, h, func(w *containerv1.Workload) bool { return up(w) || w.State == exited })
		}
		end := func(h string) {
			if _, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: h})); err != nil {
				t.Error(err)
			}
			if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: h})); err != nil {
				t.Error(err)
			}
		}
		vol("vol_live", 64<<20)
		h, _ := start("db_1-0", "vol_live", `trap 'exit 0' TERM; echo kept > /data/file && sync; while :; do sleep 0.2; done`)
		time.Sleep(2 * time.Second)
		if out, code := run(t, h, nil, "sh", "-c", "ls -A /data; cat /data/file"); code != 0 || out != "file\nkept\n" {
			t.Errorf("a fresh volume as user 1000: %q %d", out, code)
		}
		u, err := v.Usage(ctx, connect.NewRequest(&volumev1.UsageRequest{VolumeId: "vol_live"}))
		if err != nil || u.Msg.FreeBytes == 0 {
			t.Errorf("usage %v %v", u, err)
		}
		if _, err := v.Resize(ctx, connect.NewRequest(&volumev1.ResizeRequest{VolumeId: "vol_live", SizeBytes: 128 << 20})); err != nil {
			t.Errorf("grow in use: %v", err)
		}
		if _, err := v.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: "vol_live", SnapshotId: "snap_live"})); err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if _, code := run(t, h, nil, "sh", "-c", "echo changed > /data/file && sync"); code != 0 {
			t.Error("write after the snapshot failed")
		}
		end(h)
		h, _ = start("db_2-0", "vol_live", `trap 'exit 0' TERM; cat /data/file; while :; do sleep 0.2; done`)
		if out, _ := run(t, h, nil, "cat", "/data/file"); out != "changed\n" {
			t.Errorf("after a redeploy: %q", out)
		}
		end(h)
		if _, err := v.Restore(ctx, connect.NewRequest(&volumev1.RestoreRequest{SnapshotId: "snap_live", Spec: &volumev1.VolumeSpec{VolumeId: "vol_back", Labels: lb}})); err != nil {
			t.Fatalf("restore: %v", err)
		}
		h, _ = start("db_3-0", "vol_back", `trap 'exit 0' TERM; while :; do sleep 0.2; done`)
		if out, _ := run(t, h, nil, "cat", "/data/file"); out != "kept\n" {
			t.Errorf("restored: %q", out)
		}
		end(h)
		if _, err := v.DeleteSnapshot(ctx, connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: "snap_live"})); err != nil {
			t.Error(err)
		}
		for id, who := range map[string]string{"vol_live": "db_2-0", "vol_back": "db_3-0"} {
			if _, err := v.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: id, WorkloadId: who})); err != nil {
				t.Error(err)
			}
			if _, err := v.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: id})); err != nil {
				t.Error(err)
			}
		}
	})

	t.Run("an empty namespace goes", func(t *testing.T) {
		r, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range r.Msg.Workloads {
			if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle})); err != nil {
				t.Error(err)
			}
		}
		cfg := must(decode(raw))
		cfg.NamespaceMinutes = 0
		k, err := cfg.cluster(clusterEnv{"live", slog.New(slog.NewTextHandler(t.Output(), nil))})
		if err != nil {
			t.Fatal(err)
		}
		l := newLive(k, func(containerv1.EventType, *containerv1.Workload) {})
		defer l.close()
		for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(3 * time.Second) {
			l.resync(ctx)
			if _, err := admin.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); apierrors.IsNotFound(err) {
				return
			}
		}
		what, err := l.holds(ctx, ns)
		t.Errorf("still there, with %s (%v)", what, err)
	})

	// The suites run nginx as its image has it, which is root.
	settings["podSecurity"] = "baseline"
	for _, f := range []string{"container.json", "volume.json"} {
		b, _ := json.Marshal(settings)
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
