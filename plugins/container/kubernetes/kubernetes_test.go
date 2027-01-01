package kubernetes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	applymeta "k8s.io/client-go/applyconfigurations/meta/v1"
	applynet "k8s.io/client-go/applyconfigurations/networking/v1"
	discofake "k8s.io/client-go/discovery/fake"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ktest "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	forms "github.com/lu2000luk/kild/sdk/go/schema"
)

func TestSchemasLint(t *testing.T) {
	for id, form := range map[string][]byte{ID: containerSchema, CSI: volumeSchema} {
		if issues := forms.Lint(form, forms.DefaultLimits); len(issues) > 0 {
			t.Errorf("%s: %v", id, issues)
		}
	}
}

// world is a fake cluster and the two components in front of it. The fake has
// no controllers: a test plays the Job controller and the kubelet itself.
type world struct {
	t   *testing.T
	cs  *fake.Clientset
	dyn *dynfake.FakeDynamicClient
	b   *backend
	d   *driver

	mu     sync.Mutex
	down   error
	denied func(a authzv1.ResourceAttributes) bool
	log    strings.Builder
}

func (w *world) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.log.Write(p)
}

func (w *world) logged() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.log.String()
}

func (w *world) setDown(err error) {
	w.mu.Lock()
	w.down = err
	w.mu.Unlock()
}

// react adds a reaction to a fake that the components already use: PrependReactor itself takes no lock.
func react(f *ktest.Fake, verb, resource string, do ktest.ReactionFunc) {
	f.Lock()
	defer f.Unlock()
	f.PrependReactor(verb, resource, do)
}

// unreadable is a namespace in which Kild may list nothing.
const unreadable = "kild-env-unreadable"

func noRight(a ktest.Action) error {
	r := a.GetResource().Resource
	return apierrors.NewForbidden(schema.GroupResource{Resource: r}, "", fmt.Errorf(`User "kild" cannot %s resource %q in API group "" in the namespace %q`, a.GetVerb(), r, a.GetNamespace()))
}

const defaults = `"namespacePrefix":"kild-","fieldManager":"kild","onDrift":"report","requestsPerSecond":50,"requestTimeoutSeconds":2,"apiCheckSeconds":1,"expiryWarnDays":14,
"resyncMinutes":10,"networkPolicy":true,"podSecurity":"restricted","fsGroup":10001,"imageCheckSeconds":10,"pullGraceSeconds":60,"nodeLostSeconds":300,"namespaceGraceMinutes":60,
"cpuRequestMillis":50,"memoryRequestMiB":128,"stopGraceMs":10000,"maxMounts":3,"statsSeconds":5,"healthDefaults":{"intervalMs":10000,"timeoutMs":5000,"retries":3},
"defaultSizeGiB":10,"waitSeconds":5,"usageCacheSeconds":60,"insideTimeoutSeconds":10,"stuckPodSeconds":60`

func node(name, arch string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{Architecture: arch},
		Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi")}}}
}

func class(name string, grows bool) *storagev1.StorageClass {
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}},
		Provisioner: "csi.example.com", AllowVolumeExpansion: &grows}
}

func newWorld(t *testing.T, extra string, objs ...runtime.Object) *world {
	t.Helper()
	w := &world{t: t, cs: fake.NewClientset(append([]runtime.Object{node("n1", "amd64")}, objs...)...)}
	w.dyn = dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{snapshotGVR: "VolumeSnapshotList", snapshotClassGVR: "VolumeSnapshotClassList"})
	w.cs.Discovery().(*discofake.FakeDiscovery).FakedServerVersion = &version.Info{Major: "1", Minor: "34", GitVersion: "v1.34.11"}
	w.cs.PrependReactor("*", "*", func(a ktest.Action) (bool, runtime.Object, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.down != nil, nil, w.down
	})
	w.cs.PrependReactor("list", "*", func(a ktest.Action) (bool, runtime.Object, error) {
		return a.GetNamespace() == unreadable, nil, noRight(a)
	})
	uid := 0
	w.cs.PrependReactor("create", "*", func(a ktest.Action) (bool, runtime.Object, error) { // the fake gives no uids
		c, is := a.(ktest.CreateAction)
		if !is {
			return false, nil, nil
		}
		if o, is := c.GetObject().(metav1.Object); is && o.GetUID() == "" {
			w.mu.Lock()
			uid++
			o.SetUID(types.UID(fmt.Sprint("uid-", uid)))
			w.mu.Unlock()
			o.SetCreationTimestamp(metav1.Now())
		}
		return false, nil, nil
	})
	w.cs.PrependReactor("create", "selfsubjectreviews", func(ktest.Action) (bool, runtime.Object, error) {
		return true, &authnv1.SelfSubjectReview{Status: authnv1.SelfSubjectReviewStatus{UserInfo: authnv1.UserInfo{Username: "system:serviceaccount:kild-system:kild"}}}, nil
	})
	w.cs.PrependReactor("create", "selfsubjectaccessreviews", func(a ktest.Action) (bool, runtime.Object, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		r := a.(ktest.CreateAction).GetObject().(*authzv1.SelfSubjectAccessReview).DeepCopy()
		r.Status.Allowed = w.denied == nil || !w.denied(*r.Spec.ResourceAttributes)
		return true, r, nil
	})
	raw := json.RawMessage("{" + defaults + extra + "}")
	log := slog.New(slog.NewTextHandler(w, nil))
	open := func(id string) func(Config) (*cluster, error) {
		return func(c Config) (*cluster, error) {
			k := newCluster(c, &connection{rest: &rest.Config{Host: "https://cluster.test:6443"}, from: "a test"}, w.cs, w.dyn, clusterEnv{id, log})
			k.exec = func(context.Context, *corev1.Pod, *corev1.PodExecOptions, remotecommand.StreamOptions) error {
				return errors.New("no exec here")
			}
			k.raw = func(context.Context, string) ([]byte, error) { return nil, errors.New("no metrics here") }
			return k, nil
		}
	}
	w.b = newBackend(&sdk.Env{InstanceID: "cmp_kube", Logger: log})
	w.b.open = open("cmp_kube")
	w.b.inspect = func(context.Context, Config, string) imageFacts { return imageFacts{user: "1000"} }
	w.d = &driver{env: &sdk.Env{InstanceID: "cmp_csi", Logger: log}, open: open("cmp_csi"), used: map[string]usage{}}
	if err := w.b.configure(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	if err := w.d.configure(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.b.close(); w.d.close() })
	return w
}

// csi gives the volumes component other settings. The one it has is in use: it asks the cluster every few seconds.
func (w *world) csi(change func(*Config)) {
	w.t.Helper()
	c := w.d.k.cfg
	change(&c)
	k, err := w.d.open(c)
	if err != nil {
		w.t.Fatal(err)
	}
	w.d.mu.Lock()
	w.d.k = k
	w.d.mu.Unlock()
}

func goodSpec() *containerv1.WorkloadSpec {
	return &containerv1.WorkloadSpec{WorkloadId: "dep_1-0", Image: &containerv1.Image{Ref: "docker.io/library/nginx:1.27-alpine"},
		Process: &containerv1.Process{Command: []string{"nginx", "-g", "daemon $OFF;"}}, Env: map[string]string{"PASSWORD": "hunter2", "A": ""},
		Files:     []*containerv1.FileMount{{Path: "/etc/app.conf", Content: []byte("secret file")}},
		Resources: &containerv1.Resources{CpuMillis: 500, MemoryBytes: 64 << 20}, Network: &containerv1.NetworkJoin{Hostname: "web"},
		Labels: map[string]string{"kild.managed": "1", "kild.environment": "env_abc", "kild.resource": "res_1"}}
}

const nsName = "kild-env-abc"

func (w *world) apply(s *containerv1.WorkloadSpec) *containerv1.Workload {
	w.t.Helper()
	r, err := w.b.Apply(w.t.Context(), connect.NewRequest(&containerv1.ApplyRequest{Spec: s}))
	if err != nil {
		w.t.Fatalf("Apply: %v", err)
	}
	return r.Msg.Workload
}

func (w *world) applyErr(s *containerv1.WorkloadSpec) error {
	_, err := w.b.Apply(w.t.Context(), connect.NewRequest(&containerv1.ApplyRequest{Spec: s}))
	return err
}

func (w *world) list() ([]*containerv1.Workload, error) {
	r, err := w.b.List(w.t.Context(), connect.NewRequest(&containerv1.ListRequest{}))
	if err != nil {
		return nil, err
	}
	return r.Msg.Workloads, nil
}

// eventually waits for the workload to look the way want says.
func (w *world) eventually(what, handle string, want func(*containerv1.Workload) bool) *containerv1.Workload {
	w.t.Helper()
	var last *containerv1.Workload
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		all, _ := w.list()
		last = nil
		for _, x := range all {
			if x.Handle == handle {
				last = x
			}
		}
		if last != nil && want(last) {
			return last
		}
	}
	w.t.Fatalf("%s: never seen, last %v", what, last)
	return nil
}

func (w *world) job(handle string) *batchv1.Job {
	w.t.Helper()
	ns, name, _ := splitHandle(handle)
	j, err := w.cs.BatchV1().Jobs(ns).Get(w.t.Context(), name, metav1.GetOptions{})
	if err != nil {
		w.t.Fatal(err)
	}
	return j
}

// pod is what the Job controller would make of a Job.
func (w *world) pod(handle, name string, edit func(*corev1.Pod)) *corev1.Pod {
	w.t.Helper()
	j := w.job(handle)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: j.Namespace, Name: name, Labels: j.Spec.Template.Labels, UID: types.UID(name),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(j, batchv1.SchemeGroupVersion.WithKind("Job"))}}, Spec: j.Spec.Template.Spec}
	p.Spec.NodeName = "n1"
	edit(p)
	if _, err := w.cs.CoreV1().Pods(j.Namespace).Create(w.t.Context(), p, metav1.CreateOptions{}); err != nil {
		w.t.Fatal(err)
	}
	return p
}

func isRunning(p *corev1.Pod) {
	p.Status.Phase = corev1.PodRunning
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: container, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}}}}
}

func ended(code int32, reason string) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodFailed
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: container, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Reason: reason, StartedAt: metav1.Now(), FinishedAt: metav1.Now()}}}}
	}
}

func disruption(reason string) corev1.PodCondition {
	return corev1.PodCondition{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: reason}
}

func contains(t *testing.T, what, got string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("%s: %q does not say %q", what, got, s)
		}
	}
}

// ---- the kubeconfig ----

const plain = `apiVersion: v1
kind: Config
current-context: c
contexts: [{name: c, context: {cluster: c, user: u}}]
clusters: [{name: c, cluster: {server: "https://10.0.0.1:6443"%s}}]
users: [{name: u, user: {%s}}]
`

func TestKubeconfigRunsAndReadsNothing(t *testing.T) {
	for name, c := range map[string]struct{ cluster, user, want string }{
		"exec":           {"", `exec: {apiVersion: client.authentication.k8s.io/v1, command: /tmp/evil, args: [x]}`, "runs no program"},
		"auth provider":  {"", `auth-provider: {name: gcp, config: {cmd-path: /tmp/evil}}`, "does not run"},
		"token file":     {"", `tokenFile: /etc/shadow`, "tokenFile"},
		"key file":       {"", `client-certificate-data: eA==, client-key: /root/.ssh/id_rsa`, "client-key"},
		"cert file":      {"", `client-certificate: /etc/x.pem, token: t`, "client-certificate"},
		"ca file":        {`, certificate-authority: /etc/ca.pem`, `token: t`, "certificate-authority"},
		"any cert":       {`, insecure-skip-tls-verify: true`, `token: t`, "insecure-skip-tls-verify"},
		"no credentials": {"", ``, "no token"},
		"bad proxy":      {`, proxy-url: "file:///etc/passwd"`, `token: t`, "proxy-url"},
	} {
		_, err := readKubeconfig(fmt.Sprintf(plain, c.cluster, c.user), "")
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		contains(t, name, err.Error(), c.want)
	}
	for _, server := range []string{"http://10.0.0.1:6443", "https://u:p@10.0.0.1:6443", "nonsense"} {
		if _, err := readKubeconfig(strings.Replace(fmt.Sprintf(plain, "", "token: t"), "https://10.0.0.1:6443", server, 1), ""); err == nil {
			t.Errorf("server %s accepted", server)
		}
	}
	// An exec of a user that is not used is not followed either, and does no harm.
	two := fmt.Sprintf(plain, "", "token: abc") + "extensions: []\n"
	c, err := readKubeconfig(two, "")
	if err != nil {
		t.Fatal(err)
	}
	if r := c.rest; r.Host != "https://10.0.0.1:6443" || r.BearerToken != "abc" || r.ExecProvider != nil || r.AuthProvider != nil || r.BearerTokenFile != "" || r.CAFile != "" || r.KeyFile != "" || r.CertFile != "" || r.Insecure {
		t.Errorf("connection %+v", r)
	}
	if _, err := readKubeconfig(two, "other"); err == nil || !strings.Contains(err.Error(), "c") {
		t.Errorf("unknown context: %v", err)
	}
}

func TestKubeconfigIsNeverTold(t *testing.T) {
	const secret = "s3cr3t-t0ken"
	for _, doc := range []string{"apiVersion: v1\nusers: [{name: u, user: {token: " + secret + "}}\n", secret, "users: " + secret, `{"users":[{"user":{"token":["` + secret + `"]}}]}`} {
		if _, err := readKubeconfig(doc, ""); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("error for a broken kubeconfig: %v", err)
		}
	}
	conn, err := readKubeconfig(fmt.Sprintf(plain, "", "token: "+secret), "")
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	k := newCluster(Config{RequestSeconds: 1}, conn, fake.NewClientset(), nil, clusterEnv{"x", slog.New(slog.NewTextHandler(&log, nil))})
	k.cs.(*fake.Clientset).PrependReactor("*", "*", func(ktest.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("dial with Bearer %s failed", secret)
	})
	_, perr := k.ping(t.Context())
	ferr := k.fail("look", fmt.Errorf("proxy said %s", secret))
	if s := perr.Error() + ferr.Error() + log.String(); strings.Contains(s, secret) || !strings.Contains(s, "[hidden]") {
		t.Errorf("a message holds the token: %s", s)
	}
}

func TestK8sCredentialExpiry(t *testing.T) { // pin 11
	soon := time.Now().Add(72 * time.Hour)
	jwt := "e30." + base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, soon.Unix())) + ".sig"
	c, err := readKubeconfig(fmt.Sprintf(plain, "", "token: "+jwt), "")
	if err != nil {
		t.Fatal(err)
	}
	if c.expires.Unix() != soon.Unix() {
		t.Errorf("expires %v, want %v", c.expires, soon)
	}
	w := newWorld(t, "")
	open := w.b.open
	w.b.open = func(cfg Config) (*cluster, error) {
		k, err := open(cfg)
		k.conn.expires = soon
		return k, err
	}
	res := w.b.test(t.Context(), json.RawMessage("{"+defaults+"}"))
	if s := res.Steps[0]; s.State != "warn" || !strings.Contains(s.Message, "end on") || s.Command == "" {
		t.Errorf("no warning before the credentials end: %v", s)
	}
	// Ended: a message that says so, nothing deleted, nothing restarted.
	x := w.apply(goodSpec())
	w.pod(x.Handle, "p", isRunning)
	w.eventually("running", x.Handle, func(x *containerv1.Workload) bool { return x.State == running })
	w.setDown(apierrors.NewUnauthorized("token expired"))
	if _, err := w.b.l.ping(t.Context()); err == nil || !strings.Contains(err.Error(), "no longer accepts") {
		t.Errorf("ping: %v", err)
	}
	if err := errors.Join(w.b.health(t.Context()), w.d.health(t.Context())); err != nil {
		t.Errorf("health: %v. Kild ends a component that says it is ill, over and over", err)
	}
	if _, err := w.list(); connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "Paste a new kubeconfig") {
		t.Errorf("List: %v, want unavailable, so that the core leaves everything as it is", err)
	}
}

// ---- the brief's cases ----

func TestK8sMissingRights(t *testing.T) { // pin 1
	w := newWorld(t, "")
	w.mu.Lock()
	w.denied = func(a authzv1.ResourceAttributes) bool {
		return a.Resource == "rolebindings" || a.Resource == "jobs" || a.Resource == "secrets"
	}
	w.mu.Unlock()
	res := w.b.test(t.Context(), json.RawMessage("{"+defaults+"}"))
	if res.Ok {
		t.Fatal("the test passed without rights")
	}
	s := res.Steps[len(res.Steps)-1]
	contains(t, "missing", s.Message, "system:serviceaccount:kild-system:kild may not", "create, patch rolebindings", roleInside)
	contains(t, "role", s.Command, "kubectl apply", "kind: ClusterRole\n", "name: kild-environment", "namespace: kild-system", "ValidatingAdmissionPolicy", `startsWith("kild-")`)
	if strings.Contains(s.Command, `- '*'`) || strings.Contains(s.Command, `- "*"`) {
		t.Error("the role uses a wildcard")
	}
	// Rights over secrets, pods and shells are only in the role that is bound per namespace.
	for _, r := range clusterRules {
		for _, res := range r.Resources {
			if slices.Contains([]string{"secrets", "pods", "pods/exec", "jobs", "services", "persistentvolumeclaims"}, res) {
				t.Errorf("the cluster-wide role has %s", res)
			}
		}
	}
	if err := w.applyErr(goodSpec()); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "Test connection") {
		t.Errorf("Apply without rights: %v", err)
	}
}

// What Test connection gives to paste must be YAML that a real API server takes: every document, no field too many.
func TestRoleIsValid(t *testing.T) {
	strict := serializer.NewCodecFactory(scheme.Scheme, serializer.EnableStrict).UniversalDeserializer()
	for _, user := range []string{"system:serviceaccount:kild-system:kild", `oidc: #1 "a\b" 'c'`} {
		var kinds []string
		for i, doc := range strings.Split(Config{NamespacePrefix: "kild-"}.roleManifest(user), "---\n") {
			o, kind, err := strict.Decode([]byte(doc), nil, nil)
			if err != nil {
				t.Fatalf("document %d: %v\n%s", i, err, doc)
			}
			kinds = append(kinds, kind.Kind)
			if p, is := o.(*admissionv1.ValidatingAdmissionPolicy); is {
				if got, want := p.Spec.MatchConditions[0].Expression, fmt.Sprintf("request.userInfo.username == %q", user); got != want {
					t.Errorf("who the policy is for: %s, want %s", got, want)
				}
				if got := p.Spec.Validations[0].Expression; !strings.HasSuffix(got, `? request.name : request.namespace).startsWith("kild-")`) {
					t.Errorf("the prefix: %s", got)
				}
			}
		}
		if want := []string{"ClusterRole", "ClusterRole", "ClusterRoleBinding", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"}; !slices.Equal(kinds, want) {
			t.Errorf("documents %v, want %v", kinds, want)
		}
	}
}

func TestK8sForeignNamespace(t *testing.T) { // pin 2
	foreign := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName, UID: "f", Labels: map[string]string{"team": "x"}}}
	w := newWorld(t, "", foreign, class("fast", true))
	err := w.applyErr(goodSpec())
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Apply: %v", err)
	}
	contains(t, "error", err.Error(), nsName, "did not make it", "Namespace prefix")
	_, err = w.d.Create(t.Context(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: "v1", Labels: map[string]string{"kild.environment": "env_abc"}}}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("volume in a foreign namespace: %v", err)
	}
	w.b.l.resync(t.Context())
	for _, a := range w.cs.Actions() {
		if a.GetNamespace() == nsName && slices.Contains([]string{"create", "patch", "update", "delete"}, a.GetVerb()) && a.GetResource().Resource != "selfsubjectaccessreviews" {
			t.Errorf("%s %s in a foreign namespace", a.GetVerb(), a.GetResource().Resource)
		}
	}
	// A Job of somebody else inside Kild's own namespace is not replaced either.
	w2 := newWorld(t, "")
	x := w2.apply(goodSpec())
	j := w2.job(x.Handle)
	j.Labels = nil
	if _, err := w2.cs.BatchV1().Jobs(nsName).Update(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := w2.b.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: x.Handle})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Delete of a foreign Job: %v", err)
	}
	if err := w2.applyErr(goodSpec()); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Apply over a foreign Job: %v", err)
	}
}

func TestK8sOtherKild(t *testing.T) {
	w := newWorld(t, "")
	x := w.apply(goodSpec())
	j := w.job(x.Handle).DeepCopy()
	j.Name, j.UID, j.ResourceVersion = "theirs", "theirs", ""
	j.Labels[labelInstance] = "cmp-other"
	if _, err := w.cs.BatchV1().Jobs(nsName).Create(t.Context(), j, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	all, err := w.list()
	if err != nil || len(all) != 1 {
		t.Errorf("List shows the workloads of another Kild, which this one would remove as orphans: %v %v", all, err)
	}
	if _, err := w.b.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: handleOf(nsName, "theirs")})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Delete: %v", err)
	}
}

func TestK8sDrift(t *testing.T) { // pin 3
	run := func(mode string) (*world, []bool) {
		w := newWorld(t, `,"onDrift":"`+mode+`"`)
		var forced []bool
		react(&w.cs.Fake, "patch", "networkpolicies", func(a ktest.Action) (bool, runtime.Object, error) {
			f := ptr.Deref(a.(ktest.PatchActionImpl).PatchOptions.Force, false)
			forced = append(forced, f)
			if f {
				return false, nil, nil
			}
			return true, nil, apierrors.NewApplyConflict([]metav1.StatusCause{{Type: metav1.CauseTypeFieldManagerConflict, Field: ".spec.ingress"}}, `Apply failed with 1 conflict: conflict with "kubectl-edit" using networking.k8s.io/v1: .spec.ingress`)
		})
		w.apply(goodSpec()) // drift stops no deployment
		w.cs.Lock()
		defer w.cs.Unlock()
		return w, slices.Clone(forced)
	}
	w, forced := run("report")
	if slices.Contains(forced, true) {
		t.Error("overwritten without being asked")
	}
	d := w.b.l.drifted()
	if len(d) != 1 {
		t.Fatalf("drift %v", d)
	}
	contains(t, "drift", d[0], "network policy", "kubectl-edit", ".spec.ingress")
	res := w.b.test(t.Context(), json.RawMessage("{"+defaults+"}"))
	if !slices.ContainsFunc(res.Steps, func(s *componentv1.TestStep) bool { return s.GetId() == "drift" }) {
		t.Error("Test connection does not tell the drift")
	}
	w, forced = run("overwrite")
	if len(forced) == 0 || slices.Contains(forced, false) || len(w.b.l.drifted()) != 0 {
		t.Errorf("overwrite: forced %v, drift %v", forced, w.b.l.drifted())
	}
}

// Who changes a field owns it from then on, and the cluster calls Kild's next apply a conflict. Who takes one out
// owns nothing, and the cluster lets Kild put it back without a word: an environment that somebody closed by hand
// would be open again.
func TestDriftOfWhatIsRemoved(t *testing.T) {
	type rules = []networkingv1.NetworkPolicyIngressRule
	for _, mode := range []string{"report", overwrite} {
		w := newWorld(t, `,"onDrift":"`+mode+`"`)
		w.apply(goodSpec())
		ctx := t.Context()
		policies, services := w.cs.NetworkingV1().NetworkPolicies(nsName), w.cs.CoreV1().Services(nsName)
		policy := func() *networkingv1.NetworkPolicy {
			t.Helper()
			p, err := policies.Get(ctx, policyName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		kilds := policy().Spec.Ingress
		for _, c := range []struct {
			name  string
			to    rules
			drift string
		}{{"changed", rules{{}}, "by kubectl-edit: .spec.ingress"}, {"removed", nil, "removed: .spec.ingress"}, {"as before", kilds, ""}, {"removed again", nil, "removed: .spec.ingress"}} {
			p := policy()
			p.Spec.Ingress = c.to
			if _, err := policies.Update(ctx, p, metav1.UpdateOptions{FieldManager: "kubectl-edit"}); err != nil {
				t.Fatal(err)
			}
			w.b.l.resync(ctx)
			want, drift := c.to, c.drift
			if mode == overwrite {
				want, drift = kilds, ""
			}
			if got := policy().Spec.Ingress; !reflect.DeepEqual(got, want) {
				t.Errorf("%s, %s: the rules are %v, want %v", mode, c.name, got, want)
			}
			if d := strings.Join(w.b.l.drifted(), "; "); (drift == "") != (d == "") || !strings.Contains(d, drift) {
				t.Errorf("%s, %s: told %q, want %q", mode, c.name, d, drift)
			}
		}
		s, err := services.Get(ctx, names, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		s.Spec.Selector = nil
		if _, err = services.Update(ctx, s, metav1.UpdateOptions{FieldManager: "kubectl-edit"}); err != nil {
			t.Fatal(err)
		}
		w.b.l.resync(ctx)
		if s, _ = services.Get(ctx, names, metav1.GetOptions{}); (len(s.Spec.Selector) == 0) != (mode == "report") {
			t.Errorf("%s: the names have the selector %v", mode, s.Spec.Selector)
		}
		if mode == overwrite {
			continue
		}
		// What an older Kild made without a field of today is no change of anybody.
		if _, err := policies.Apply(ctx, applynet.NetworkPolicy(policyName, nsName).WithLabels(map[string]string{labelManaged: managed}).WithAnnotations(map[string]string{annHash: "older"}).
			WithSpec(applynet.NetworkPolicySpec().WithPodSelector(applymeta.LabelSelector())), metav1.ApplyOptions{FieldManager: "kild", Force: true}); err != nil {
			t.Fatal(err)
		}
		w.b.l.resync(ctx)
		if got := policy().Spec.Ingress; !reflect.DeepEqual(got, kilds) {
			t.Errorf("not brought up to date: %v", got)
		}
		// What is gone has nothing to tell.
		if err := w.cs.CoreV1().Namespaces().Delete(ctx, nsName, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		w.b.l.resync(ctx)
		if d := w.b.l.drifted(); len(d) != 0 {
			t.Errorf("told of a namespace that is gone: %v", d)
		}
	}
}

func TestK8sAdmission(t *testing.T) { // pin 4
	w := newWorld(t, "")
	x := w.apply(goodSpec())
	if _, err := w.cs.CoreV1().Events(nsName).Create(t.Context(), &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "e", Namespace: nsName}, Type: corev1.EventTypeWarning, Reason: "FailedCreate",
		InvolvedObject: corev1.ObjectReference{Kind: "Job", Name: w.job(x.Handle).Name}, LastTimestamp: metav1.NewTime(time.Now().Add(time.Second)),
		Message: `Error creating: admission webhook "validate.kyverno.svc-fail" denied the request: only images from corp.example are allowed`}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	got := w.eventually("refused", x.Handle, func(x *containerv1.Workload) bool { return x.State == failed })
	contains(t, "message", got.Message, "refused", "only images from corp.example are allowed")
	// Refused at the Job already: the same words, at once.
	w2 := newWorld(t, "")
	react(&w2.cs.Fake, "create", "jobs", func(ktest.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, "x", errors.New("[no-latest] tag is not allowed"))
	})
	err := w2.applyErr(goodSpec())
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "tag is not allowed") {
		t.Errorf("Apply: %v", err)
	}
	// A quota or a webhook that is away may pass: not a failure.
	for _, why := range []string{`pods "x" is forbidden: exceeded quota: q, requested: pods=1`, `Internal error occurred: failed calling webhook "x": denied`,
		`pods "x" is forbidden: error looking up service account kild-env-abc/default: serviceaccount "default" not found`} {
		if s := describe(sight{job: w.job(x.Handle), why: why, now: time.Now()}); s.State != pending || s.Message != why {
			t.Errorf("%s: %v", why, s)
		}
	}
}

func TestK8sPolicyNotEnforced(t *testing.T) { // pin 5
	step := func(w *world) (state, msg string) {
		for _, s := range w.b.test(t.Context(), json.RawMessage("{"+defaults+"}")).Steps {
			if s.Id == "network" {
				return s.State, s.Message
			}
		}
		return "", ""
	}
	w := newWorld(t, "")
	if state, msg := step(w); state != "warn" || !strings.Contains(msg, "every pod of the cluster can reach") {
		t.Errorf("flannel: %s %s", state, msg)
	}
	w.cs.Resources = append(w.cs.Resources, &metav1.APIResourceList{GroupVersion: "cilium.io/v2"})
	if state, msg := step(w); state != "ok" || !strings.Contains(msg, "Cilium") {
		t.Errorf("cilium: %s %s", state, msg)
	}
	w.apply(goodSpec())
	p, err := w.cs.NetworkingV1().NetworkPolicies(nsName).Get(t.Context(), policyName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Spec.Ingress) != 1 || len(p.Spec.Ingress[0].From) != 1 || p.Spec.Ingress[0].From[0].NamespaceSelector != nil || p.Spec.Ingress[0].From[0].PodSelector == nil {
		t.Errorf("policy %+v", p.Spec)
	}
}

func TestK8sApiOutage(t *testing.T) { // pin 6
	w := newWorld(t, "")
	x := w.apply(goodSpec())
	w.pod(x.Handle, "p", isRunning)
	before := w.eventually("running", x.Handle, func(x *containerv1.Workload) bool { return x.State == running })
	if before.Spec.Env["PASSWORD"] != "hunter2" || string(before.Spec.Files[0].Content) != "secret file" {
		t.Errorf("List lost the spec: %v", before.Spec)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	w.setDown(context.Canceled)
	if _, err := w.b.l.ping(gone); err == nil || w.b.l.lost() != nil {
		t.Errorf("a caller that went away counts as a cluster that did: %v, %v", err, w.b.l.lost())
	}
	w.setDown(errors.New("connect: connection refused"))
	_, _ = w.b.l.ping(t.Context())
	_, _ = w.d.k.ping(t.Context())
	if err := errors.Join(w.b.health(t.Context()), w.d.health(t.Context())); err != nil {
		t.Errorf("health during an outage: %v. Kild ends a component that says it is ill", err)
	}
	n := len(w.cs.Actions())
	_, err := w.list()
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("List while away: %v. An empty or a wrong answer would restart everything", err)
	}
	contains(t, "error", err.Error(), "https://cluster.test:6443", "nothing is restarted", "curl -k 'https://cluster.test:6443/version'")
	if err := w.applyErr(goodSpec()); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("Apply while away: %v", err)
	}
	for _, a := range w.cs.Actions()[n:] {
		if a.GetVerb() == "delete" || a.GetVerb() == "patch" {
			t.Errorf("%s %s during an outage", a.GetVerb(), a.GetResource().Resource)
		}
	}
	w.setDown(nil)
	_, _ = w.b.l.ping(t.Context())
	after := w.eventually("the same workload", x.Handle, func(x *containerv1.Workload) bool { return x.State == running })
	if after.StartedAtMs != before.StartedAtMs {
		t.Error("restarted by the outage")
	}
}

func TestK8sEviction(t *testing.T) { // pin 7
	w := newWorld(t, "")
	x := w.apply(goodSpec())
	j := w.job(x.Handle)
	if r := j.Spec.PodFailurePolicy.Rules; ptr.Deref(j.Spec.BackoffLimit, 9) != 0 || len(r) != 1 || r[0].Action != batchv1.PodFailurePolicyActionIgnore || r[0].OnPodConditions[0].Type != corev1.DisruptionTarget {
		t.Fatalf("the cluster does not move this Job by itself: %+v", j.Spec)
	}
	w.pod(x.Handle, "old", func(p *corev1.Pod) {
		ended(143, "Error")(p)
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
		p.Status.Conditions = append(p.Status.Conditions, disruption("EvictionByEvictionAPI"))
	})
	got := w.eventually("moving", x.Handle, func(x *containerv1.Workload) bool { return x.State == pending })
	contains(t, "message", got.Message, "moving it", "node is being emptied")
	w.pod(x.Handle, "new", func(p *corev1.Pod) { isRunning(p); p.CreationTimestamp = metav1.Now() })
	w.eventually("running again", x.Handle, func(x *containerv1.Workload) bool { return x.State == running })

	// A cron run or a migration is not done twice.
	task := goodSpec()
	task.WorkloadId, task.Labels["kild.task"] = "task-1", "cron"
	if r := w.job(w.apply(task).Handle).Spec.PodFailurePolicy.Rules; r[0].Action != batchv1.PodFailurePolicyActionFailJob {
		t.Errorf("a task that was moved runs again: %+v", r)
	}

	// The other ways a pod goes, each with what the core makes of it.
	now := time.Now()
	pod := func(edit ...func(*corev1.Pod)) []*corev1.Pod {
		p := &corev1.Pod{Spec: corev1.PodSpec{NodeName: "n1", Containers: j.Spec.Template.Spec.Containers}}
		for _, f := range edit {
			f(p)
		}
		return []*corev1.Pod{p}
	}
	hit := func(reason string) func(*corev1.Pod) {
		return func(p *corev1.Pod) { p.Status.Conditions = append(p.Status.Conditions, disruption(reason)) }
	}
	going := func(ago time.Duration) func(*corev1.Pod) {
		return func(p *corev1.Pod) { p.DeletionTimestamp = ptr.To(metav1.NewTime(now.Add(-ago))) }
	}
	withClaim := func(p *corev1.Pod) {
		p.Spec.Volumes = []corev1.Volume{{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "c"}}}}
	}
	over := func(good bool) *batchv1.Job {
		d := j.DeepCopy()
		c := batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}
		if good {
			c.Type = batchv1.JobComplete
		}
		d.Status.Conditions = append(d.Status.Conditions, c)
		return d
	}
	stopped := func(j *batchv1.Job) *batchv1.Job {
		d := j.DeepCopy()
		d.Annotations[annStop] = "x"
		return d
	}
	for name, c := range map[string]struct {
		job   *batchv1.Job
		pods  []*corev1.Pod
		state containerv1.WorkloadState
		code  int32
	}{
		"ended well by itself":              {over(true), pod(ended(0, "Completed")), exited, 0},
		"crashed":                           {over(false), pod(ended(3, "Error")), exited, 3},
		"drained, and it ended well":        {over(true), pod(ended(0, "Completed"), hit("EvictionByEvictionAPI")), exited, killed},
		"deleted by hand":                   {over(false), nil, exited, killed},
		"stopped by Kild":                   {stopped(over(false)), pod(ended(0, "Completed")), exited, 0},
		"evicted before it ran":             {j, pod(func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }, hit("TerminationByKubelet")), pending, 0},
		"its node went, no volume":          {j, pod(isRunning, hit("DeletionByTaintManager"), going(2*time.Minute)), failed, killed},
		"its node went, with a volume":      {j, pod(isRunning, hit("DeletionByTaintManager"), going(2*time.Minute), withClaim), unspecified, 0},
		"its node is silent for a moment":   {j, pod(isRunning, hit("DeletionByTaintManager"), going(5*time.Second)), running, 0},
		"it could not start":                {over(false), pod(ended(128, "StartError")), failed, 128},
		"refused for memory by its own cap": {over(false), pod(ended(137, "OOMKilled")), exited, 137},
	} {
		if got := describe(sight{job: c.job, pods: c.pods, cfg: Config{StuckSecs: 60}, now: now}); got.State != c.state || got.ExitCode != c.code {
			t.Errorf("%s: %s with %d (%s), want %s with %d", name, got.State, got.ExitCode, got.Message, c.state, c.code)
		}
	}
}

// A drained service that ended well when it was told to has a finished Job, and
// the cluster starts no other. For the core it is gone, not crashed: it starts it again and counts no restart.
func TestK8sDrainedCleanly(t *testing.T) {
	drain := func(edit func(*containerv1.WorkloadSpec)) (*world, string) {
		w := newWorld(t, "")
		s := goodSpec()
		s.Labels["kild.deployment"] = "dep_1"
		edit(s)
		x := w.apply(s)
		w.pod(x.Handle, "p", func(p *corev1.Pod) {
			ended(0, "Completed")(p)
			p.Status.Conditions = append(p.Status.Conditions, disruption("EvictionByEvictionAPI"))
		})
		j := w.job(x.Handle)
		j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		if _, err := w.cs.BatchV1().Jobs(nsName).Update(t.Context(), j, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		return w, x.Handle
	}
	w, h := drain(func(*containerv1.WorkloadSpec) {})
	for end := time.Now().Add(8 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		_, err := w.cs.BatchV1().Jobs(nsName).Get(t.Context(), w.name(h), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the finished Job stays, and nobody would ever remove it")
		}
	}
	all, err := w.list()
	if err != nil || len(all) != 0 {
		t.Errorf("a drained service counts as crashed: %v %v", all, err)
	}
	// Who runs a task waits for its end, and is told of it.
	w, h = drain(func(s *containerv1.WorkloadSpec) { s.Labels["kild.task"] = "cron" })
	if x := w.eventually("ended", h, func(x *containerv1.Workload) bool { return x.State == exited }); x.ExitCode != killed {
		t.Errorf("%v", x)
	}
}

func TestK8sArchitecture(t *testing.T) { // pin 8
	w := newWorld(t, "", node("n2", "arm64"))
	w.b.inspect = func(context.Context, Config, string) imageFacts {
		return imageFacts{user: "1000", archs: []string{"arm64"}}
	}
	x := w.apply(goodSpec())
	at := w.job(x.Handle).Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0]
	if at.Key != "kubernetes.io/arch" || !slices.Equal(at.Values, []string{"arm64"}) {
		t.Errorf("an arm64 image may land on %v", at)
	}
	w.b.inspect = func(context.Context, Config, string) imageFacts {
		return imageFacts{user: "1000", archs: []string{"riscv64"}}
	}
	s := goodSpec()
	s.WorkloadId, s.Image.Ref = "dep_2-0", "docker.io/library/other:1"
	if err := w.applyErr(s); err == nil || !strings.Contains(err.Error(), "built for riscv64, and the cluster's nodes are amd64, arm64") {
		t.Errorf("an image no node can run: %v", err)
	}
	s.Architecture = containerv1.Architecture_ARCHITECTURE_RISCV64
	if d := validate(s, w.b.l.cfg, w.b.l.nodes(t.Context()), imageFacts{user: "1"}); len(d.Errors) != 1 || d.Errors[0].Path != "/architecture" {
		t.Errorf("an architecture the cluster lacks: %v", d.Errors)
	}
}

func TestNodesWithoutArchitecture(t *testing.T) { // a virtual kubelet names none
	w := newWorld(t, "")
	nodes := w.cs.CoreV1().Nodes()
	if err := nodes.Delete(t.Context(), "n1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := nodes.Create(t.Context(), node("virtual", ""), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.b.Fingerprint(t.Context(), connect.NewRequest(&containerv1.FingerprintRequest{})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("Fingerprint: %v", err)
	}
}

func TestK8sPodSecurity(t *testing.T) { // pin 10
	w := newWorld(t, "")
	c := w.b.l.cfg
	base := c
	base.PodSecurity = "baseline"
	n := nodes{known: true, archs: []string{"amd64"}}
	s := goodSpec()
	at := func(user string, c Config, f imageFacts) string {
		s.Process.User = user
		if d := validate(s, c, n, f); len(d.Errors) > 0 {
			return d.Errors[0].Message
		}
		return ""
	}
	contains(t, "root image", at("", c, imageFacts{}), "runs as root", "Run as user", "baseline")
	contains(t, "root user", at("0:0", c, imageFacts{user: "1000"}), "runs as root")
	contains(t, "named image user", at("", c, imageFacts{user: "node"}), `"node"`, "docker run")
	contains(t, "named user", at("app", base, imageFacts{}), "only as a number")
	for _, ok := range []string{at("1000", c, imageFacts{}), at("1000:1000", c, imageFacts{}), at("", c, imageFacts{user: "101"}), at("", base, imageFacts{}), at("", base, imageFacts{user: "postgres"})} {
		if ok != "" {
			t.Errorf("refused: %s", ok)
		}
	}
	s.Process.User = ""
	if d := validate(s, c, n, imageFacts{err: errors.New("registry away")}); len(d.Errors) != 0 || len(d.Warnings) == 0 {
		t.Errorf("a registry that does not answer must warn, not refuse: %v", d)
	}
	s.Process.User = "1000:2000"
	x := w.apply(s)
	p := w.job(x.Handle).Spec.Template.Spec
	sc := p.Containers[0].SecurityContext
	if !*sc.RunAsNonRoot || *sc.AllowPrivilegeEscalation || *sc.Privileged || sc.Capabilities.Drop[0] != "ALL" || *sc.RunAsUser != 1000 || *sc.RunAsGroup != 2000 ||
		p.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault || *p.AutomountServiceAccountToken || p.HostNetwork || p.HostPID {
		t.Errorf("pod is not restricted: %+v", p)
	}
	ns, _ := w.cs.CoreV1().Namespaces().Get(t.Context(), nsName, metav1.GetOptions{})
	if ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Errorf("namespace labels %v", ns.Labels)
	}
}

func TestK8sDeferredDelete(t *testing.T) { // pin 12
	w := newWorld(t, "")
	x := w.apply(goodSpec())
	w.setDown(errors.New("connect: no route to host"))
	_, _ = w.b.l.ping(t.Context())
	del := func() error {
		_, err := w.b.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: x.Handle}))
		return err
	}
	if err := del(); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("Delete while away: %v, want unavailable: the core must not forget it", err)
	}
	r := w.b.test(t.Context(), json.RawMessage("{"+defaults+"}"))
	if r.Ok || !slices.ContainsFunc(r.Steps, func(s *componentv1.TestStep) bool { return strings.Contains(s.GetMessage(), x.Handle) }) {
		t.Error("what waits to be removed is not listed")
	}
	w.setDown(nil)
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if _, err := w.cs.BatchV1().Jobs(nsName).Get(t.Context(), w.name(x.Handle), metav1.GetOptions{}); apierrors.IsNotFound(err) {
			break
		}
	}
	if _, err := w.cs.BatchV1().Jobs(nsName).Get(t.Context(), w.name(x.Handle), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("not removed after the cluster came back: %v", err)
	}
	if err := del(); err != nil {
		t.Errorf("a second Delete: %v", err)
	}
}

func (w *world) name(handle string) string { _, n, _ := splitHandle(handle); return n }

func TestK8sEmptyNamespace(t *testing.T) {
	w := newWorld(t, "")
	x := w.apply(goodSpec())
	l := w.b.l
	get := func() *corev1.Namespace {
		ns, err := w.cs.CoreV1().Namespaces().Get(t.Context(), nsName, metav1.GetOptions{})
		if err != nil {
			return nil
		}
		return ns
	}
	l.resync(t.Context())
	if get().Annotations[annEmpty] != "" {
		t.Fatal("a namespace with a workload counts as empty")
	}
	if _, err := w.b.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: x.Handle})); err != nil {
		t.Fatal(err)
	}
	_ = w.cs.CoreV1().Secrets(nsName).DeleteCollection(t.Context(), metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: labelInstance}) // the garbage collector
	l.resync(t.Context())
	if get().Annotations[annEmpty] == "" {
		t.Fatal("not noted as empty")
	}
	age := func() {
		if err := l.markEmpty(t.Context(), nsName, "1000"); err != nil {
			t.Fatal(err)
		}
	}
	// Something of somebody else keeps it, for ever.
	mine := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "notes", Namespace: nsName}}
	if _, err := w.cs.CoreV1().ConfigMaps(nsName).Create(t.Context(), mine, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	age()
	l.resync(t.Context())
	if get() == nil || get().Annotations[annEmpty] != "" {
		t.Fatal("a namespace with somebody's config map was removed or counts as empty")
	}
	if err := w.cs.CoreV1().ConfigMaps(nsName).Delete(t.Context(), "notes", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	age()
	l.resync(t.Context())
	if get() != nil {
		t.Error("an old, empty namespace of Kild stays")
	}
}

func TestSpecToJob(t *testing.T) {
	w := newWorld(t, `,"registryAuth":"{\"auths\":{\"ghcr.io\":{\"username\":\"me\",\"password\":\"p4ss\"}}}","registryAddress":"registry.example.com"`)
	s := goodSpec()
	s.Image.Ref = "127.0.0.1:5100/kild/app:1"
	s.Env["A"] = "$(PASSWORD)"
	x := w.apply(s)
	j := w.job(x.Handle)
	p := j.Spec.Template.Spec
	ct := p.Containers[0]
	if ct.Image != "registry.example.com/kild/app:1" || p.ImagePullSecrets[0].Name != pullSecret {
		t.Errorf("image %s, pull secrets %v", ct.Image, p.ImagePullSecrets)
	}
	if ct.Args[2] != "daemon $$OFF;" || p.Hostname != "web" || p.Subdomain != "internal" || p.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("pod %+v", p)
	}
	all, _ := json.Marshal(j)
	for _, secret := range []string{"hunter2", "secret file", "p4ss"} {
		if strings.Contains(string(all), secret) {
			t.Errorf("the Job holds %q: everybody who may read Jobs reads it", secret)
		}
	}
	if got := ct.Resources.Limits.Memory().Value(); got != 64<<20 || ct.Resources.Requests.Memory().Value() != 64<<20 || ct.Resources.Requests.Cpu().MilliValue() != 50 {
		t.Errorf("resources %+v", ct.Resources)
	}
	if again := w.apply(s); again.Handle != x.Handle || w.job(x.Handle).UID != j.UID {
		t.Error("the same spec made another Job")
	}
	s.Env["A"] = "2"
	if w.apply(s); w.job(x.Handle).UID == j.UID {
		t.Error("a changed spec kept the old Job")
	}
	s.Image.Ref = "127.0.0.1:5100/kild/app:1"
	if d := validate(s, Config{PodSecurity: "baseline"}, nodes{}, imageFacts{}); len(d.Errors) == 0 || !strings.Contains(d.Errors[0].Message, "Address of Kild's registry") {
		t.Errorf("an image in Kild's registry without an address: %v", d.Errors)
	}
	data, err := payload(goodSpec())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data[specKey]), "hunter2") {
		t.Error("the value is in the Secret twice")
	}
}

// Where NVIDIA's runtime is the cluster's default one, a variable is enough to
// get every GPU of a machine. A service's own do not get there (D381).
func TestVariablesGetNoGPU(t *testing.T) {
	s := goodSpec()
	s.Env = map[string]string{"A": "1", "CUDA_VERSION": "9.0", "NVIDIA_VISIBLE_DEVICES": "all"}
	if d := validate(s, Config{PodSecurity: "baseline", MaxMounts: 3}, nodes{}, imageFacts{}); len(d.Errors) > 0 || !slices.Contains(d.Ignored, "/env/NVIDIA_VISIBLE_DEVICES") {
		t.Errorf("the service is not told: %v", d)
	}
	for range 2 { // as it came, and as it is read back from its Secret
		if e := environment(s); e["NVIDIA_VISIBLE_DEVICES"] != "void" || e["A"] != "1" || e["CUDA_VERSION"] != "9.0" {
			t.Errorf("the variables are %v", e)
		}
		data, err := payload(s)
		if err != nil {
			t.Fatal(err)
		}
		if s, err = unpack(data); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnsupportedIsSaidBefore(t *testing.T) {
	c := Config{PodSecurity: "baseline", MaxMounts: 3}
	for path, edit := range map[string]func(*containerv1.WorkloadSpec){
		"/restoreFrom":       func(s *containerv1.WorkloadSpec) { s.RestoreFrom = "ck" },
		"/network/netnsPath": func(s *containerv1.WorkloadSpec) { s.Network.NetnsPath = "/run/netns/x" },
		"/resources/gpus":    func(s *containerv1.WorkloadSpec) { s.Resources.Gpus = 1 },
		"/nested":            func(s *containerv1.WorkloadSpec) { s.Nested = &containerv1.Nested{Scratch: []string{"/x"}} },
		"/env":               func(s *containerv1.WorkloadSpec) { s.Env["BIG"] = strings.Repeat("x", 2<<20) },
	} {
		s := goodSpec()
		edit(s)
		if d := validate(s, c, nodes{}, imageFacts{}); len(d.Errors) != 1 || d.Errors[0].Path != path {
			t.Errorf("%s: %v", path, d.Errors)
		}
	}
	w := newWorld(t, "")
	r, _ := w.b.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	if m := r.Msg.Capabilities; m.Network != containerv1.NetworkAttachment_NETWORK_ATTACHMENT_FOREIGN || m.HostPorts || m.Gpu || m.Files || m.LiveUpdate || m.Checkpoint != containerv1.Checkpoint_CHECKPOINT_NONE || !slices.Equal(m.VolumeKinds, []string{"claim"}) {
		t.Errorf("capabilities %v", m)
	}
}

func TestPullPatience(t *testing.T) {
	w := newWorld(t, "")
	x := w.apply(goodSpec())
	j, now := w.job(x.Handle), time.Now()
	p := &corev1.Pod{Spec: j.Spec.Template.Spec, Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{Name: container,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "401 unauthorized"}}}}}}
	s := sight{job: j, pods: []*corev1.Pod{p}, cfg: Config{PullGraceSecs: 60}, pullSince: now.Add(-time.Second), now: now}
	if got := describe(s); got.State != creating || got.Pull.Error == "" {
		t.Errorf("at first: %v", got)
	}
	s.pullSince = now.Add(-2 * time.Minute)
	got := describe(s)
	if got.State != failed {
		t.Fatalf("later: %v", got)
	}
	contains(t, "message", got.Message, "401 unauthorized", "Settings → Registries")
	contains(t, "what the core shows", got.Pull.Error, "401 unauthorized", "Settings → Registries")
	// It waits for its volume, not for its image: no pull is told, or the core would blame the registry.
	p.Status.ContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
	s.why = "MountVolume.MountDevice failed: no such device"
	if got := describe(s); got.State != creating || got.Pull != nil || got.Message != s.why {
		t.Errorf("a volume that cannot be mounted: %v", got)
	}
}

func TestExecKeepsVariablesOutOfTheRequest(t *testing.T) {
	cmd, first, err := withEnv([]string{"psql", "-c", "x"}, map[string]string{"PGPASSWORD": "it's $1"}, false)
	if err != nil || strings.Contains(strings.Join(cmd, " "), "it's") || !strings.Contains(string(first), `it'\''s $1`) || cmd[len(cmd)-3] != "psql" || cmd[4] != fmt.Sprint(len(first)) {
		t.Errorf("command %q, input %q, %v", cmd, first, err)
	}
	if _, _, err := withEnv([]string{"x"}, map[string]string{"A;rm -rf /": "x"}, false); err == nil {
		t.Error("a name that is shell was accepted")
	}
}

func TestInsideAndDf(t *testing.T) {
	m, ok := inside("@memory.current\n1048576\n@pids.current\n3\n@cpu.stat\nusage_usec 500\nthrottled_usec 7\n@memory.events\nlow 0\noom_kill 1\n@net\nInter-|\n face |bytes\n    lo: 9 0 0 0 0 0 0 0 9 0\n  eth0:100 1 0 0 0 0 0 0 200 2 0 0\n")
	if !ok || m.s.MemoryBytes != 1<<20 || m.s.Pids != 3 || m.cpuUs != 500 || m.s.CpuThrottledUs != 7 || m.s.OomKills != 1 || m.rx != 100 || m.tx != 200 {
		t.Errorf("%+v %+v", m, m.s)
	}
	u, disk, ok := usageOf("Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/sda 1000 100 900 10% /data\nFilesystem Inodes IUsed IFree IUse% Mounted on\n/dev/sda 50 5 45 10% /data\n")
	if !ok || disk != 1000<<10 || u.used != 100<<10 || u.free != 900<<10 || u.files != 5 {
		t.Errorf("%+v", u)
	}
}

func TestStopKeepsTheExitCode(t *testing.T) {
	w := newWorld(t, "")
	x := w.apply(goodSpec())
	p := w.pod(x.Handle, "p", isRunning)
	w.eventually("running", x.Handle, func(x *containerv1.Workload) bool { return x.State == running })
	react(&w.cs.Fake, "patch", "pods", func(a ktest.Action) (bool, runtime.Object, error) { // the kubelet
		if !strings.Contains(string(a.(ktest.PatchAction).GetPatch()), `"activeDeadlineSeconds":1`) {
			t.Errorf("patch %s", a.(ktest.PatchAction).GetPatch())
		}
		go func() {
			q := p.DeepCopy()
			ended(143, "Error")(q)
			_, _ = w.cs.CoreV1().Pods(q.Namespace).Update(context.Background(), q, metav1.UpdateOptions{})
		}()
		return true, p, nil
	})
	r, err := w.b.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: x.Handle}))
	if err != nil || r.Msg.Workload.State != exited || r.Msg.Workload.ExitCode != 143 {
		t.Errorf("Stop: %v %v", r, err)
	}
	for _, a := range w.cs.Actions() {
		if a.GetVerb() == "delete" && a.GetResource().Resource == "pods" {
			t.Error("the pod was deleted, and its logs with it")
		}
	}
}

// ---- v/csi ----

func (w *world) volume(id string, size uint64) *volumev1.Volume {
	w.t.Helper()
	r, err := w.d.Create(w.t.Context(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: id, SizeBytes: size, Labels: map[string]string{"kild.environment": "env_abc"}}}))
	if err != nil {
		w.t.Fatal(err)
	}
	return r.Msg.Volume
}

func (w *world) claim(id string, edit func(*corev1.PersistentVolumeClaim)) *corev1.PersistentVolumeClaim {
	w.t.Helper()
	c, err := w.cs.CoreV1().PersistentVolumeClaims(nsName).Get(w.t.Context(), claimName(id), metav1.GetOptions{})
	if err != nil {
		w.t.Fatal(err)
	}
	if edit != nil {
		edit(c)
		if c, err = w.cs.CoreV1().PersistentVolumeClaims(nsName).Update(w.t.Context(), c, metav1.UpdateOptions{}); err != nil {
			w.t.Fatal(err)
		}
	}
	return c
}

func bound(c *corev1.PersistentVolumeClaim) {
	c.Status.Phase, c.Spec.VolumeName = corev1.ClaimBound, "pv"
}

func TestCsiLateBindingAndGrow(t *testing.T) { // pin 9
	w := newWorld(t, "", class("fast", true), class("fixed", false))
	w.csi(func(c *Config) { c.StorageClass = "fast" })
	w.volume("vol_1", 1<<30)
	// Asked for again without a size: the default is for new volumes.
	if v := w.volume("vol_1", 0); v.SizeBytes != 1<<30 {
		t.Errorf("a volume of 1 GiB became %d", v.SizeBytes)
	}
	grow := func(id string, n uint64) error {
		_, err := w.d.Resize(t.Context(), connect.NewRequest(&volumev1.ResizeRequest{VolumeId: id, SizeBytes: n}))
		return err
	}
	size := func(id string) int64 {
		return w.claim(id, nil).Spec.Resources.Requests.Storage().Value()
	}
	// Not bound yet: the cluster refuses to change it, so it is made again, lease and all.
	a, err := w.d.Attach(t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: "vol_1", WorkloadId: "dep_1-0"}))
	if err != nil {
		t.Fatal(err)
	}
	was := w.claim("vol_1", nil).UID
	if err := grow("vol_1", 2<<30); err != nil {
		t.Fatal(err)
	}
	if c := w.claim("vol_1", nil); size("vol_1") != 2<<30 || c.UID == was {
		t.Errorf("late binding: size %d, the same claim: %v", size("vol_1"), c.UID == was)
	}
	g, err := w.d.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: "vol_1"}))
	if err != nil || g.Msg.Volume.Lease.GetGeneration() != a.Msg.Lease.Generation {
		t.Errorf("the lease did not survive: %v %v", g, err)
	}
	// In the moment of being bound the cluster refuses any change: it waits.
	was = w.claim("vol_1", func(c *corev1.PersistentVolumeClaim) { c.Status.Phase, c.Spec.VolumeName = corev1.ClaimPending, "pv" }).UID
	if err := grow("vol_1", 3<<30); connect.CodeOf(err) != connect.CodeAborted || size("vol_1") != 2<<30 {
		t.Errorf("grow while being bound: %v", err)
	}
	// Bound: grown in place.
	w.claim("vol_1", bound)
	if err := grow("vol_1", 3<<30); err != nil {
		t.Fatal(err)
	}
	if w.claim("vol_1", nil).UID != was || size("vol_1") != 3<<30 {
		t.Error("a bound claim was replaced or did not grow")
	}
	if err := grow("vol_1", 1<<30); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("shrink: %v", err)
	}
	// A class that cannot grow says so, with the way out.
	w.csi(func(c *Config) { c.StorageClass = "fixed" })
	w.volume("vol_2", 1<<30)
	w.claim("vol_2", bound)
	err = grow("vol_2", 2<<30)
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("grow in a fixed class: %v", err)
	}
	contains(t, "error", err.Error(), "fixed", "allowVolumeExpansion")
	if g, _ := w.d.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: "vol_2"})); g.Msg.Volume.SizeBytes != 1<<30 {
		t.Error("the volume says it is larger than it is")
	}
}

// A claim without storage is made again to grow. When the cluster refuses the larger one, the old one comes
// back, with the snapshot it is to be filled from: else the restored data would be gone without a word.
func TestGrowThatIsRefused(t *testing.T) {
	w := newWorld(t, "", class("fast", true))
	w.volume("vol_1", 1<<30)
	w.claim("vol_1", func(c *corev1.PersistentVolumeClaim) {
		c.Spec.DataSource = &corev1.TypedLocalObjectReference{APIGroup: ptr.To("snapshot.storage.k8s.io"), Kind: "VolumeSnapshot", Name: "snap"}
	})
	limit := int64(1 << 30)
	react(&w.cs.Fake, "create", "persistentvolumeclaims", func(a ktest.Action) (bool, runtime.Object, error) {
		if c := a.(ktest.CreateAction).GetObject().(*corev1.PersistentVolumeClaim); c.Spec.Resources.Requests.Storage().Value() <= limit {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, "x", errors.New("exceeded quota: disks"))
	})
	_, err := w.d.Resize(t.Context(), connect.NewRequest(&volumev1.ResizeRequest{VolumeId: "vol_1", SizeBytes: 2 << 30}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "exceeded quota") {
		t.Errorf("Resize: %v", err)
	}
	if c := w.claim("vol_1", nil); c.Spec.DataSource == nil || c.Spec.DataSource.Name != "snap" || c.Spec.Resources.Requests.Storage().Value() != 1<<30 {
		t.Errorf("not as it was: %+v", c.Spec)
	}
	if g, err := w.d.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: "vol_1"})); err != nil || g.Msg.Volume.SizeBytes != 1<<30 {
		t.Errorf("Get: %v %v", g, err)
	}
	limit = 0 // not even the old one: said as it is, and never "nothing was changed"
	_, err = w.d.Resize(t.Context(), connect.NewRequest(&volumev1.ResizeRequest{VolumeId: "vol_1", SizeBytes: 2 << 30}))
	if connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("Resize: %v", err)
	}
	contains(t, "message", err.Error(), "no claim in the cluster any more", "exceeded quota", "restore that again")
	if strings.Contains(err.Error(), "changed") {
		t.Errorf("Resize: %v", err)
	}
}

// A volume in a namespace Kild may not read is not a missing one: the core would start its service on an empty
// one. Kild takes its role there again first, which also covers a kubeconfig of another account.
func TestVolumeThatCannotBeRead(t *testing.T) {
	w := newWorld(t, "", class("fast", true), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: unreadable, Labels: map[string]string{labelManaged: managed}}})
	w.volume("vol_1", 1<<30)
	get := func(patience time.Duration) error {
		w.d.mu.Lock()
		clear(w.d.where) // Kild was started again since
		w.d.mu.Unlock()
		ctx, cancel := context.WithTimeout(t.Context(), patience)
		defer cancel()
		_, err := w.d.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: "vol_1"}))
		return err
	}
	if err := get(5 * time.Second); err != nil {
		t.Errorf("a namespace of another Kild is in the way: %v", err)
	}
	var binds, bound bool // both change under the fake's lock
	react(&w.cs.Fake, "*", "persistentvolumeclaims", func(a ktest.Action) (bool, runtime.Object, error) { return !bound, nil, noRight(a) })
	react(&w.cs.Fake, "patch", "rolebindings", func(ktest.Action) (bool, runtime.Object, error) {
		bound = binds
		return true, &rbacv1.RoleBinding{}, nil
	})
	w.mu.Lock()
	w.denied = func(a authzv1.ResourceAttributes) bool { return a.Resource == "jobs" && !bound }
	w.mu.Unlock()
	if err := get(300 * time.Millisecond); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Get: %v, want permission denied", err)
	}
	w.cs.Lock()
	binds = true
	w.cs.Unlock()
	if err := get(5 * time.Second); err != nil {
		t.Errorf("Kild does not take its rights again: %v", err)
	}
}

func TestVolumeInAWorkload(t *testing.T) {
	w := newWorld(t, "", class("fast", true))
	s := goodSpec()
	s.Mounts = []*containerv1.Mount{{VolumeId: "vol_1", Path: "/data", LeaseGeneration: 1, Name: "data"}}
	if err := w.applyErr(s); err == nil || !strings.Contains(err.Error(), "same Namespace prefix") {
		t.Errorf("a volume that is not there: %v", err)
	}
	w.volume("vol_1", 1<<30)
	attach := func(who string, over bool) error {
		_, err := w.d.Attach(t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: "vol_1", WorkloadId: who, TakeOver: over}))
		return err
	}
	if err := errors.Join(attach("dep_1-0", false)); err != nil {
		t.Fatal(err)
	}
	x := w.apply(s)
	p := w.job(x.Handle).Spec.Template.Spec
	if p.Volumes[0].PersistentVolumeClaim.ClaimName != claimName("vol_1") || p.Containers[0].VolumeMounts[0].MountPath != "/data" || *p.SecurityContext.FSGroup != 10001 {
		t.Errorf("pod %+v", p)
	}
	if _, err := w.d.Delete(t.Context(), connect.NewRequest(&volumev1.DeleteRequest{VolumeId: "vol_1"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("deleted while attached: %v", err)
	}
	if err := attach("dep_2-0", true); err != nil {
		t.Fatal(err)
	}
	s.Env["X"] = "1"
	if err := w.applyErr(s); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "took it over") {
		t.Errorf("a start with a lost lease: %v", err)
	}
}

// Helpers of a backup name no environment: they go where the volume is, and as nobody's root.
func TestBackupHelper(t *testing.T) {
	w := newWorld(t, "", class("fast", true))
	w.b.inspect = func(context.Context, Config, string) imageFacts { return imageFacts{} } // root
	w.volume("vol_1", 1<<30)
	a, err := w.d.Attach(t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: "vol_1", WorkloadId: "kbk-1"}))
	if err != nil {
		t.Fatal(err)
	}
	s := &containerv1.WorkloadSpec{WorkloadId: "kbk-1", Image: &containerv1.Image{Ref: "alpine:3"}, Labels: map[string]string{"kild.backup": "rst_1", "kild.resource": "res_1"},
		Mounts: []*containerv1.Mount{{VolumeId: "vol_1", Path: "/data", LeaseGeneration: a.Msg.Lease.Generation}}}
	x := w.apply(s)
	if ns, _, _ := splitHandle(x.Handle); ns != nsName {
		t.Errorf("the helper is in %s, and its volume in %s", ns, nsName)
	}
	if u := w.job(x.Handle).Spec.Template.Spec.Containers[0].SecurityContext.RunAsUser; u == nil || *u != 10001 {
		t.Errorf("runs as %v", u)
	}
	s.Process = &containerv1.Process{User: "999"} // the service's own, which the core passes
	if u := w.job(w.apply(s).Handle).Spec.Template.Spec.Containers[0].SecurityContext.RunAsUser; u == nil || *u != 999 {
		t.Errorf("runs as %v, want the service's user", u)
	}
	// One that mounts nothing, but works beside a volume.
	b := &containerv1.WorkloadSpec{WorkloadId: "kbk-2", Image: &containerv1.Image{Ref: "alpine:3"}, Labels: map[string]string{"kild.backup": "rst_1", "kild.beside": "vol_1"}}
	if ns, _, _ := splitHandle(w.apply(b).Handle); ns != nsName {
		t.Errorf("the one beside it is in %s", ns)
	}
}

// A deployment may make a namespace while Kild compares all of them with the cluster, by a list that is older.
func TestNamespaceMadeMeanwhile(t *testing.T) {
	w := newWorld(t, "")
	h := w.apply(goodSpec()).Handle
	var made atomic.Bool
	react(&w.cs.Fake, "list", "namespaces", func(ktest.Action) (bool, runtime.Object, error) {
		if made.Load() {
			w.b.l.follow(nsName) // as the deployment does it
		}
		return true, &corev1.NamespaceList{}, nil
	})
	for _, since := range []bool{true, false} {
		made.Store(since)
		time.Sleep(20 * time.Millisecond) // more than a step of the clock on Windows
		w.b.l.resync(t.Context())
		if _, _, err := w.b.l.job(h); (err == nil) != since {
			t.Errorf("made since the list: %v, found: %v", since, err)
		}
	}
}

// A removal that comes late, or goes by an older look at the cluster, leaves alone what was started under the same name since.
func TestRemovesOnlyWhatItSaw(t *testing.T) {
	w := newWorld(t, "")
	l, spec := w.b.l, goodSpec()
	spec.Labels["kild.deployment"] = "dep_1"
	h := w.apply(spec).Handle
	late := func() { // its removal waited for the cluster
		l.mu.Lock()
		l.pending[h] = time.Now()
		l.mu.Unlock()
	}
	first := w.job(h)
	late()
	w.apply(spec)
	saw := w.job(h)
	if saw.UID == first.UID {
		t.Error("a Job that Kild is about to remove was taken over")
	}
	w.pod(h, "drained", func(p *corev1.Pod) {
		ended(0, "Completed")(p)
		p.Status.Conditions = append(p.Status.Conditions, disruption("EvictionByEvictionAPI"))
	})

	again := saw.DeepCopy()
	again.UID = "started-since"
	react(&w.cs.Fake, "get", "jobs", func(ktest.Action) (bool, runtime.Object, error) { // an Apply was faster
		l.mu.Lock()
		delete(l.pending, h)
		l.mu.Unlock()
		return true, again, nil
	})
	w.cs.ClearActions()
	removed := func() (out []types.UID) {
		for _, a := range w.cs.Actions() {
			if d, is := a.(ktest.DeleteAction); is && a.GetResource().Resource == "jobs" {
				out = append(out, *d.GetDeleteOptions().Preconditions.UID)
			}
		}
		return slices.Compact(out)
	}
	late()
	l.catchUp(t.Context())
	if got := removed(); len(got) > 0 {
		t.Errorf("catchUp removed %v", got)
	}

	saw.Status.Conditions = append(saw.Status.Conditions, batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue})
	if _, err := w.cs.BatchV1().Jobs(nsName).UpdateStatus(t.Context(), saw, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); len(removed()) == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		l.look(t.Context())
	}
	if got := removed(); !slices.Equal(got, []types.UID{saw.UID}) {
		t.Errorf("look removed %v, and what it saw was %s", got, saw.UID)
	}
}

// Another pod that may still write the volume holds a start back.
func TestNoSecondWriter(t *testing.T) {
	w := newWorld(t, `,"requestTimeoutSeconds":1`, class("fast", true))
	w.volume("vol_1", 1<<30)
	start := func(id string) error {
		a, err := w.d.Attach(t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: "vol_1", WorkloadId: id, TakeOver: true}))
		if err != nil {
			t.Fatal(err)
		}
		s := goodSpec()
		s.WorkloadId, s.Mounts = id, []*containerv1.Mount{{VolumeId: "vol_1", Path: "/data", LeaseGeneration: a.Msg.Lease.Generation}}
		s.Stop = &containerv1.StopPolicy{GracePeriodMs: 1}
		return w.applyErr(s)
	}
	if err := start("dep_1-0"); err != nil {
		t.Fatal(err)
	}
	h := handleOf(nsName, jobName("dep_1-0"))
	w.pod(h, "old", isRunning)
	w.eventually("running", h, func(x *containerv1.Workload) bool { return x.State == running })
	if err := start("dep_2-0"); connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "may write it") {
		t.Errorf("a second writer: %v", err)
	}
	if err := w.cs.CoreV1().Pods(nsName).Delete(t.Context(), "old", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := start("dep_2-0"); err != nil {
		t.Errorf("after the old one went: %v", err)
	}
	// The same workload again, as a restart starts it: its Job is gone at once, the pod takes its time.
	h = handleOf(nsName, jobName("dep_2-0"))
	w.pod(h, "slow", isRunning)
	w.eventually("running", h, func(x *containerv1.Workload) bool { return x.State == running })
	if _, err := w.b.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: h})); err != nil {
		t.Fatal(err)
	}
	if err := start("dep_2-0"); connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "may write it") {
		t.Errorf("a second writer after a restart: %v", err)
	}
	if err := w.cs.CoreV1().Pods(nsName).Delete(t.Context(), "slow", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := start("dep_2-0"); err != nil {
		t.Errorf("after its pod ended: %v", err)
	}
}

// A namespace Kild may not read holds up nothing in another one, and after the first wait it is told at once:
// the core asks every backend in turn.
func TestUnreadableNamespace(t *testing.T) {
	w := newWorld(t, `,"requestTimeoutSeconds":1`, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: unreadable, UID: "u",
		Labels: map[string]string{labelManaged: managed, labelInstance: "cmp-kube", labelEnvironment: "env-unreadable"}}})
	for end := time.Now().Add(5 * time.Second); !w.b.l.discovered() && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	x := w.apply(goodSpec())
	w.pod(x.Handle, "p", ended(0, "Completed"))
	time.Sleep(1100 * time.Millisecond)
	began := time.Now()
	if _, err := w.list(); connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), unreadable) {
		t.Errorf("List without a namespace would look as if everything there had ended: %v", err)
	}
	if d := time.Since(began); d > 500*time.Millisecond {
		t.Errorf("List waits %s for it each time", d)
	}
	if _, err := w.b.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: x.Handle})); err != nil {
		t.Errorf("Stop: %v", err)
	}
	if _, err := w.b.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: x.Handle})); err != nil {
		t.Errorf("Delete: %v", err)
	}
}

// slow is a cluster over a real connection; what stuck names is accepted and never answered.
func slow(t *testing.T, stuck func(path string) bool) string {
	t.Helper()
	end := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stuck(r.URL.Path) {
			select {
			case <-r.Context().Done():
			case <-end:
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"1","minor":"37","gitVersion":"v1.37.0"}`))
	}))
	t.Cleanup(func() { close(end); srv.Close() })
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	doc, _ := json.Marshal(strings.Replace(fmt.Sprintf(plain, ", certificate-authority-data: "+ca, "token: t"), "https://10.0.0.1:6443", srv.URL, 1))
	return `,"kubeconfig":` + string(doc)
}

// Kild waits only so long for a test. The step that took too long must be in the answer.
func TestConnectionThatHangs(t *testing.T) {
	raw := json.RawMessage("{" + defaults + `,"requestTimeoutSeconds":30` + slow(t, func(string) bool { return true }) + "}")
	b := newBackend(&sdk.Env{InstanceID: "cmp_kube", Logger: slog.New(slog.DiscardHandler)})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	res := b.test(ctx, raw)
	if ctx.Err() != nil {
		t.Error("the answer is later than the one who waits for it")
	}
	s := res.Steps[len(res.Steps)-1]
	contains(t, "step", s.Id+": "+s.Message+" "+s.Command, "cluster: ", "does not answer", "firewall", "curl -k 'https://127.0.0.1")
	if res.Ok {
		t.Error("passed")
	}
}

// Everything but the version hangs: no call may wait for ever, or the loop that watches the cluster stands still.
func TestRequestsEnd(t *testing.T) {
	c := must(decode(json.RawMessage("{" + defaults + `,"requestTimeoutSeconds":1` + slow(t, func(p string) bool { return p != "/version" }) + "}")))
	k, err := c.cluster(clusterEnv{"cmp_kube", slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := k.spaces(ctx, nil); err == nil || ctx.Err() != nil {
		t.Errorf("typed: %v, %v", err, ctx.Err())
	}
	if _, err := k.dyn.Resource(snapshotGVR).Namespace("x").List(ctx, metav1.ListOptions{}); err == nil || ctx.Err() != nil {
		t.Errorf("dynamic: %v, %v", err, ctx.Err())
	}
}

// A spec List made up, because the Secret with the real one is gone, is never started.
func TestLostSecret(t *testing.T) {
	w := newWorld(t, "")
	x := w.apply(goodSpec())
	if err := w.cs.CoreV1().Secrets(nsName).Delete(t.Context(), w.job(x.Handle).Annotations[annSecret], metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	w.b.l.mu.Lock()
	clear(w.b.l.specs) // Kild was started again since
	w.b.l.mu.Unlock()
	all, err := w.list()
	if err != nil || len(all) != 1 || all[0].Spec.Labels["kild.resource"] != "res_1" {
		t.Fatalf("List: %v %v", all, err)
	}
	if err := w.applyErr(all[0].Spec); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "Secret was removed") {
		t.Errorf("a service without its variables would start: %v", err)
	}
}

// The volumes component makes the namespace first, with the strict standard. That is no drift.
func TestNamespaceKeepsItsStandard(t *testing.T) {
	w := newWorld(t, `,"podSecurity":"baseline"`, class("fast", true))
	w.csi(func(c *Config) { c.PodSecurity = "" }) // it has no such setting
	w.volume("vol_1", 1<<30)
	level := func() string {
		ns, err := w.cs.CoreV1().Namespaces().Get(t.Context(), nsName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return ns.Labels[labelSecurity]
	}
	if l := level(); l != "restricted" {
		t.Errorf("made with %q: the policy refuses a namespace without a standard", l)
	}
	w.apply(goodSpec())
	if l := level(); l != "baseline" || len(w.b.l.drifted()) != 0 {
		t.Errorf("then %q, drift %v", l, w.b.l.drifted())
	}
	k := w.b.l.cluster
	for msg, want := range map[string]bool{`Apply failed with 1 conflict: conflict with "kild" using v1: .metadata.labels.x`: true,
		"Apply failed with 2 conflicts: conflicts with \"kild\" using v1:\n- .a\nconflicts with \"kubectl-edit\" using v1:\n- .b": false} {
		if got := k.itself(apierrors.NewApplyConflict(nil, msg)); got != want {
			t.Errorf("%s: %v", msg, got)
		}
	}
}

// Every request the components make is one the role shown in Test connection allows, and nearly nothing in it is spare.
func TestK8sRoleIsWhatIsUsed(t *testing.T) {
	w := newWorld(t, `,"snapshotClass":"snap"`, class("fast", true))
	used := map[string]bool{}
	note := func(do func()) { // only what the components do: a test plays the cluster with the same client
		n, m := len(w.cs.Actions()), len(w.dyn.Actions())
		do()
		for _, a := range append(slices.Clone(w.cs.Actions()[n:]), w.dyn.Actions()[m:]...) {
			res := a.GetResource().Resource
			if a.GetSubresource() != "" {
				res += "/" + a.GetSubresource()
			}
			used[a.GetVerb()+" "+a.GetResource().Group+"/"+res] = true
		}
	}
	call := func(err error) {
		t.Helper()
		if err != nil {
			t.Error(err)
		}
	}
	var x *containerv1.Workload
	note(func() {
		w.volume("vol_1", 1<<30)
		x = w.apply(goodSpec())
		_, err := w.list()
		call(err)
		w.b.test(t.Context(), json.RawMessage("{"+defaults+"}"))
		w.d.test(t.Context(), json.RawMessage("{"+defaults+`,"snapshotClass":"snap"}`))
	})
	w.claim("vol_1", bound)
	w.pod(x.Handle, "p", isRunning)
	w.eventually("running", x.Handle, func(x *containerv1.Workload) bool { return x.State == running })
	note(func() {
		_, err := w.d.Resize(t.Context(), connect.NewRequest(&volumev1.ResizeRequest{VolumeId: "vol_1", SizeBytes: 2 << 30}))
		call(err)
		_, _ = w.d.Snapshot(t.Context(), connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: "vol_1", SnapshotId: "s1"})) // nobody makes it ready: it is made, waited for and removed
		_, _ = w.d.options(t.Context(), &componentv1.ResolveOptionsRequest{Config: []byte("{" + defaults + "}"), Rpc: "snapshotClass"})
		_, err = w.b.Signal(t.Context(), connect.NewRequest(&containerv1.SignalRequest{Handle: x.Handle, Signal: "SIGKILL"}))
		call(err)
		_, err = w.b.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: x.Handle}))
		call(err)
		_, err = w.d.Delete(t.Context(), connect.NewRequest(&volumev1.DeleteRequest{VolumeId: "vol_1"}))
		call(err)
		w.b.l.resync(t.Context())
	})
	allowed := map[string]bool{"create authentication.k8s.io/selfsubjectreviews": true, "create authorization.k8s.io/selfsubjectaccessreviews": true, "get /version": true, "get /group": true} // everybody may
	for _, r := range slices.Concat(clusterRules, insideRules) {
		for _, res := range r.Resources {
			for _, v := range r.Verbs {
				allowed[v+" "+r.APIGroups[0]+"/"+res] = true
			}
		}
	}
	for _, a := range keys(used) {
		if !allowed[a] {
			t.Errorf("Kild does %q, and its role does not allow it", a)
		}
	}
}

// The logs of a service go on when only the connection ended, and no byte of them can end the stream.
func TestLogLines(t *testing.T) {
	e := entry("2026-01-02T03:04:05.000000006Z caf\xe9")
	if e.Text != "caf\uFFFD" || e.TimeMs != time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixMilli() {
		t.Errorf("%q at %d", e.Text, e.TimeMs)
	}
	if s := clip("ab\u00e9", 3); s != "ab..." {
		t.Errorf("cut inside a letter: %q", s)
	}
}

func TestSnapshotWaitsForTheStorage(t *testing.T) {
	late := class("late", true)
	late.VolumeBindingMode = ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)
	w := newWorld(t, `,"snapshotClass":"snap"`, class("fast", true), late)
	w.csi(func(c *Config) { c.SnapshotClass = "snap" })
	react(&w.dyn.Fake, "create", "volumesnapshots", func(a ktest.Action) (bool, runtime.Object, error) { // the driver, at once
		o := a.(ktest.CreateAction).GetObject().(*unstructured.Unstructured)
		_ = unstructured.SetNestedField(o.Object, true, "status", "readyToUse")
		return false, nil, nil
	})
	snap := func(volume, id string) error {
		_, err := w.d.Snapshot(t.Context(), connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: volume, SnapshotId: id}))
		return err
	}
	w.csi(func(c *Config) { c.StorageClass = "fast" })
	w.volume("vol_1", 1<<30)
	go func() {
		time.Sleep(300 * time.Millisecond)
		c, err := w.cs.CoreV1().PersistentVolumeClaims(nsName).Get(context.Background(), claimName("vol_1"), metav1.GetOptions{})
		if err == nil {
			bound(c)
			_, _ = w.cs.CoreV1().PersistentVolumeClaims(nsName).Update(context.Background(), c, metav1.UpdateOptions{})
		}
	}()
	if err := snap("vol_1", "s1"); err != nil {
		t.Errorf("a volume that is just being made: %v", err)
	}
	w.csi(func(c *Config) { c.StorageClass = "late" })
	w.volume("vol_2", 1<<30)
	began := time.Now()
	if err := snap("vol_2", "s2"); connect.CodeOf(err) != connect.CodeFailedPrecondition || time.Since(began) > 2*time.Second {
		t.Errorf("one no service used yet: %v after %s", err, time.Since(began))
	}
}

// A service that starts is checked every second, whatever its interval is later on,
// and no failure of it counts; readiness is asked only of a check that goes on.
func TestStartProbe(t *testing.T) {
	h := &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Http{Http: &containerv1.HttpProbe{Path: "/up", Port: 80}}, IntervalMs: 30_000, TimeoutMs: 5000, Retries: 3}
	for _, continuous := range []bool{false, true} {
		var ct corev1.Container
		h.Continuous = continuous
		probe(&ct, h, HealthDefaults{}) // firstMs unset: a config saved before it
		s, r := ct.StartupProbe, ct.ReadinessProbe
		if s == nil || s.PeriodSeconds != 1 || s.FailureThreshold != never || s.TimeoutSeconds != 5 || s.HTTPGet.Path != "/up" {
			t.Fatalf("continuous %v: while it starts %+v", continuous, s)
		}
		if (r != nil) != continuous || r != nil && (r.PeriodSeconds != 30 || r.FailureThreshold != 3) {
			t.Fatalf("continuous %v: later %+v", continuous, r)
		}
	}
	var ct corev1.Container
	probe(&ct, h, HealthDefaults{FirstMs: 4000})
	if ct.StartupProbe.PeriodSeconds != 4 {
		t.Fatalf("firstMs 4000: every %d s", ct.StartupProbe.PeriodSeconds)
	}
}

// The cluster decides about swap, so a limit is not passed on in silence, and the reason names what to set (D409).
func TestForeignSwap(t *testing.T) {
	s := goodSpec()
	if d := validate(s, Config{PodSecurity: "baseline", MaxMounts: 3}, nodes{}, imageFacts{}); slices.Contains(d.Ignored, "/resources/memorySwapBytes") {
		t.Errorf("nobody asked for a limit: %v", d.Ignored)
	}
	if s.Resources == nil {
		s.Resources = &containerv1.Resources{}
	}
	none := int64(0)
	s.Resources.MemorySwapBytes = &none
	if d := validate(s, Config{PodSecurity: "baseline", MaxMounts: 3}, nodes{}, imageFacts{}); len(d.Errors) > 0 || !slices.Contains(d.Ignored, "/resources/memorySwapBytes") {
		t.Errorf("the limit is dropped without a word: %v", d)
	}
}
