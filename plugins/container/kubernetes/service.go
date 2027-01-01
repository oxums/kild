package kubernetes

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

type backend struct {
	containerv1connect.UnimplementedContainerServiceHandler
	env     *sdk.Env
	open    func(Config) (*cluster, error)
	inspect func(context.Context, Config, string) imageFacts

	mu     sync.Mutex
	l      *live
	images map[string]imageFacts
	subs   map[chan event]bool
	locks  map[string]*turn // one Apply, Stop or Delete of a workload at a time
	pipes  map[string]*pipe // port-forward connections by pod
	stats  map[string]*measured
}

type event struct {
	t  containerv1.EventType
	w  *containerv1.Workload
	at time.Time
}

func newBackend(env *sdk.Env) *backend {
	b := &backend{env: env, inspect: inspectImage, images: map[string]imageFacts{}, subs: map[chan event]bool{},
		locks: map[string]*turn{}, pipes: map[string]*pipe{}, stats: map[string]*measured{}}
	b.open = func(c Config) (*cluster, error) { return c.cluster(clusterEnv{env.InstanceID, env.Logger}) }
	return b
}

func (b *backend) configure(_ context.Context, raw json.RawMessage) error {
	c, err := decode(raw)
	if err != nil {
		return err
	}
	if _, _, err := c.logins(); err != nil {
		return err
	}
	k, err := b.open(c) // does not ask the cluster: Kild also starts while it is away
	if err != nil {
		return err
	}
	l := newLive(k, b.publish)
	b.mu.Lock()
	old := b.l
	b.l = l
	clear(b.images)
	b.mu.Unlock()
	if old != nil {
		old.close()
		old.mu.Lock()
		l.pending = maps.Clone(old.pending) // a new kubeconfig after the old one ended: what waited for the cluster still does
		old.mu.Unlock()
	}
	l.start()
	return nil
}

func (b *backend) close() {
	b.mu.Lock()
	l := b.l
	b.l = nil
	for _, p := range b.pipes {
		p.close()
	}
	b.mu.Unlock()
	if l != nil {
		l.close()
	}
}

// health is of this program. A cluster that is away is told by every call and
// the log: Kild ends a component that says it is ill, and a new one could not reach it either.
func (b *backend) health(context.Context) error {
	_, err := b.live()
	return err
}

func (b *backend) live() (*live, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.l == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("c/kubernetes is not configured yet"))
	}
	return b.l, nil
}

type turn struct {
	sync.Mutex
	users int
}

func (b *backend) lock(id string) func() {
	b.mu.Lock()
	m := b.locks[id]
	if m == nil {
		m = &turn{}
		b.locks[id] = m
	}
	m.users++
	b.mu.Unlock()
	m.Lock()
	return func() {
		m.Unlock()
		b.mu.Lock()
		if m.users--; m.users == 0 {
			delete(b.locks, id)
		}
		b.mu.Unlock()
	}
}

func (b *backend) publish(t containerv1.EventType, w *containerv1.Workload) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- event{t, w, time.Now()}:
		default: // too slow: it is told so and asks again from the start
			delete(b.subs, ch)
			close(ch)
		}
	}
}

// ---- what it can do ----

func (l *live) nodes(ctx context.Context) nodes {
	l.mu.Lock()
	n, at := l.nodes_, l.nodesAt
	l.mu.Unlock()
	if time.Since(at) < time.Minute || l.lost() != nil {
		return n
	}
	list, err := l.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return n
	}
	n = nodes{known: true, total: len(list.Items)}
	for i := range list.Items {
		x := &list.Items[i]
		if a := x.Status.NodeInfo.Architecture; a != "" && !slices.Contains(n.archs, a) {
			n.archs = append(n.archs, a)
		}
		if ready(x) && !x.Spec.Unschedulable {
			n.ready++
		}
		n.cpu += uint32(max(0, x.Status.Allocatable.Cpu().Value()))       //nolint:gosec // cores
		n.memory += uint64(max(0, x.Status.Allocatable.Memory().Value())) //nolint:gosec // checked
		n.kernel = x.Status.NodeInfo.KernelVersion
	}
	slices.Sort(n.archs)
	l.mu.Lock()
	l.nodes_, l.nodesAt = n, time.Now()
	l.mu.Unlock()
	return n
}

func ready(n *corev1.Node) bool {
	return slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

func (b *backend) GetCapabilities(ctx context.Context, _ *connect.Request[containerv1.GetCapabilitiesRequest]) (*connect.Response[containerv1.GetCapabilitiesResponse], error) {
	c := &containerv1.Capabilities{Isolation: containerv1.Isolation_ISOLATION_PROCESS, ExecTty: true, Checkpoint: containerv1.Checkpoint_CHECKPOINT_NONE,
		VolumeKinds: []string{claimKind}, Network: containerv1.NetworkAttachment_NETWORK_ATTACHMENT_FOREIGN, RestartSurvival: true, PortForward: true, MaxMounts: 3,
		MemorySoftLimitReason: "a pod has a hard memory limit only",
		SwapLimit:             &containerv1.SwapLimit{Reason: "the cluster decides who may use swap, not Kild. Set memorySwap.swapBehavior in the kubelet's configuration on its nodes"},
		PauseReason:           "Kubernetes cannot pause a pod, and services do not sleep in a cluster"}
	if l, err := b.live(); err == nil {
		c.MaxMounts = uint32(max(1, l.cfg.MaxMounts)) //nolint:gosec // the schema caps it at 16
		for _, a := range l.nodes(ctx).archs {
			if x := archOf(a); x != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED {
				c.NativeArchitectures = append(c.NativeArchitectures, x)
			}
		}
	}
	if len(c.NativeArchitectures) == 0 { // not asked yet: what Kild's own builds are for
		c.NativeArchitectures = []containerv1.Architecture{archOf(runtime.GOARCH)}
	}
	return connect.NewResponse(&containerv1.GetCapabilitiesResponse{Capabilities: c}), nil
}

func (b *backend) Fingerprint(ctx context.Context, _ *connect.Request[containerv1.FingerprintRequest]) (*connect.Response[containerv1.FingerprintResponse], error) {
	l, err := b.live()
	if err != nil {
		return nil, err
	}
	v, err := l.ping(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	n := l.nodes(ctx)
	if len(n.archs) == 0 {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("the cluster shows no node a service could run on. Press Test connection on the Kubernetes component: the right to list them may be missing"))
	}
	arch := archOf(n.archs[0])
	if slices.Contains(n.archs, runtime.GOARCH) {
		arch = archOf(runtime.GOARCH)
	}
	return connect.NewResponse(&containerv1.FingerprintResponse{Os: "linux", Kernel: n.kernel, Architecture: arch, CpuCores: n.cpu, MemoryBytes: n.memory, Runtimes: []string{"kubernetes"},
		Attributes: map[string]string{"kubernetes": v.GitVersion, "nodes": fmt.Sprint(n.total), "architectures": strings.Join(n.archs, ",")}}), nil
}

func (b *backend) Validate(ctx context.Context, req *connect.Request[containerv1.ValidateRequest]) (*connect.Response[containerv1.ValidateResponse], error) {
	l, err := b.live()
	if err != nil {
		return nil, err
	}
	s := req.Msg.Spec
	return connect.NewResponse(&containerv1.ValidateResponse{Diagnostics: validate(s, l.cfg, l.nodes(ctx), b.facts(ctx, l.cfg.withLogin(req.Msg.ImageAuth), s.GetImage().GetRef(), s.GetImage().GetDigest()))}), nil
}

// ---- Apply ----

func (b *backend) Apply(ctx context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	l, err := b.live()
	if err != nil {
		return nil, err
	}
	s := req.Msg.Spec
	n, f := l.nodes(ctx), b.facts(ctx, l.cfg.withLogin(req.Msg.ImageAuth), s.GetImage().GetRef(), s.GetImage().GetDigest())
	s = helper(s, l.cfg, f)
	if d := validate(s, l.cfg, n, f); len(d.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: %s", d.Errors[0].Path, d.Errors[0].Message))
	}
	if s.RuntimeHints[hintLost] != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the variables and files of this workload are gone: its Secret was removed from the cluster, not by Kild. Kild starts it again from its deployment"))
	}
	if err := l.lost(); err != nil {
		return nil, err
	}
	env, err := l.envFor(ctx, s)
	if err != nil {
		return nil, err
	}
	ns, err := l.space(ctx, env, true)
	if err != nil {
		return nil, err
	}
	name := jobName(s.WorkloadId)
	h := handleOf(ns, name)
	defer b.lock(h)()
	if err := l.prepare(ctx, ns); err != nil {
		return nil, err
	}
	w := l.follow(ns)
	if err := l.settled(ctx, ns); err != nil {
		return nil, err
	}
	l.mu.Lock()
	_, unwanted := l.pending[h] // the Job that is there: catchUp may be about to remove it
	delete(l.pending, h)
	l.mu.Unlock()

	p := plan{namespace: ns, name: name, labels: l.labels(), hash: specHash(s), secret: name + "-" + random(), login: req.Msg.ImageAuth.GetPassword() != ""}
	if p.image, err = l.cfg.ref(s.Image.Ref, s.Image.Digest); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	switch a := s.Architecture; {
	case a != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED:
		p.archs = []string{archName(a)}
	case len(f.archs) > 0:
		p.archs = f.archs
	case slices.Contains(n.archs, runtime.GOARCH) && len(n.archs) > 1: // built here, most likely
		p.archs = []string{runtime.GOARCH}
	}
	if p.claims, err = l.claimsOf(ctx, ns, s); err != nil {
		return nil, err
	}

	jobs := l.cs.BatchV1().Jobs(ns)
	j, err := jobs.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		j = nil
	case err != nil:
		return nil, l.fail("look for the workload", err)
	case !l.mine(j):
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the namespace %s has a Job %s that this Kild did not make, so it is left alone. Remove it when nobody needs it: kubectl -n %s delete job %s", ns, name, ns, name))
	}
	if j != nil {
		_, ended, _ := jobDone(j)
		if unwanted || j.DeletionTimestamp != nil || ended || j.Annotations[annHash] != p.hash || j.Annotations[annStop] != "" {
			if err := l.replace(ctx, j); err != nil {
				return nil, err
			}
			j = nil
		} else {
			p.secret = j.Annotations[annSecret]
		}
	}
	if err := l.alone(ctx, ns, j, s, p.claims); err != nil {
		return nil, err
	}
	if j == nil {
		if j, err = jobs.Create(ctx, build(s, p, l.cfg), metav1.CreateOptions{FieldManager: l.cfg.FieldManager}); err != nil {
			return nil, l.fail("start the workload", err)
		}
	}
	if ptr.Deref(j.Spec.Suspend, false) { // new, or Kild ended between these steps
		data, err := payload(s)
		if err != nil {
			return nil, err
		}
		owner := metav1.NewControllerRef(j, batchv1.SchemeGroupVersion.WithKind("Job"))
		owner.BlockOwnerDeletion = nil // OpenShift wants a right over the Job's finalizers for it
		_, err = l.cs.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: p.secret, Labels: l.labels(),
			OwnerReferences: []metav1.OwnerReference{*owner}}, Data: data, Immutable: ptr.To(true)}, metav1.CreateOptions{FieldManager: l.cfg.FieldManager})
		if (err == nil || apierrors.IsAlreadyExists(err)) && p.login {
			// shortcut: a pod that moves to another node after a short-lived login ended (GitHub's, ECR's) cannot
			// pull there until the next deployment; write the Secret again when a login is renewed if that is met.
			_, doc, _ := l.cfg.withLogin(req.Msg.ImageAuth).logins() // made of one login right here: it parses
			_, err = l.cs.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: p.secret + loginSuffix, Labels: l.labels(),
				OwnerReferences: []metav1.OwnerReference{*owner}}, Type: corev1.SecretTypeDockerConfigJson, Data: map[string][]byte{corev1.DockerConfigJsonKey: doc}, Immutable: ptr.To(true)},
				metav1.CreateOptions{FieldManager: l.cfg.FieldManager})
		}
		if err == nil || apierrors.IsAlreadyExists(err) {
			var on *batchv1.Job
			if on, err = jobs.Patch(ctx, name, types.MergePatchType, []byte(`{"spec":{"suspend":false}}`), metav1.PatchOptions{FieldManager: l.cfg.FieldManager}); err == nil {
				j = on
			}
		}
		if err != nil {
			_ = jobs.Delete(context.WithoutCancel(ctx), name, only(j))
			return nil, l.fail("start the workload", err)
		}
	}
	l.mu.Lock()
	l.specs[j.UID] = s
	delete(l.gone, h)
	l.mu.Unlock()
	// The answer is of the Job just made: the watch may be a moment behind.
	for range 40 {
		if x, err := w.jobs.Get(name); err == nil && x.UID == j.UID && !ptr.Deref(x.Spec.Suspend, false) || done(ctx) {
			break
		}
		sleep(ctx, 50*time.Millisecond)
	}
	return connect.NewResponse(&containerv1.ApplyResponse{Workload: l.withSpec(l.workload(j, w), j)}), nil
}

// helper gives a container Kild works in (a backup, a restore) a user where none
// may be root and nobody named one: the volume group's number, which can write every volume.
func helper(s *containerv1.WorkloadSpec, c Config, f imageFacts) *containerv1.WorkloadSpec {
	if uid, _, ok := uidOf(f.user); s.GetLabels()["kild.backup"] == "" || c.PodSecurity != rootless || s.GetProcess().GetUser() != "" || ok && uid != 0 {
		return s
	}
	s = proto.CloneOf(s)
	if s.Process == nil {
		s.Process = &containerv1.Process{}
	}
	s.Process.User = strconv.FormatInt(c.FSGroup, 10)
	return s
}

// envFor is the environment whose namespace a workload goes to. The helpers of a
// backup or an upgrade say none: they go where the volume is that they work on.
func (l *live) envFor(ctx context.Context, s *containerv1.WorkloadSpec) (string, error) {
	volume := s.Labels["kild.beside"]
	if len(s.Mounts) > 0 {
		volume = s.Mounts[0].VolumeId
	}
	if s.Labels[coreEnvironment] != "" || volume == "" {
		return envOf(s.Labels), nil
	}
	spaces, err := l.spaces(ctx, nil)
	if err != nil {
		return "", err
	}
	for i := range spaces {
		c, err := l.cs.CoreV1().PersistentVolumeClaims(spaces[i].Name).Get(ctx, claimName(volume), metav1.GetOptions{})
		switch {
		case err == nil && ours(c) && spaces[i].Labels[labelEnvironment] != "":
			return spaces[i].Labels[labelEnvironment], nil
		case err != nil && !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err): // forbidden: another Kild's
			return "", l.fail("look for the volume "+volume, err)
		}
	}
	return envOf(s.Labels), nil // claimsOf says what is missing
}

// alone waits until no pod but those of own can write the volumes of a workload: none of another workload, and
// none of an earlier Job of the same one, which a restart deletes and whose pod ends in its own time. The
// lease says who may write; a pod on a node that does not answer has not heard of it.
func (l *live) alone(ctx context.Context, ns string, own *batchv1.Job, s *containerv1.WorkloadSpec, volumes map[string]string) error {
	mine := map[string]bool{}
	for _, m := range s.Mounts {
		if !m.ReadOnly {
			mine[volumes[m.VolumeId]] = true
		}
	}
	if len(mine) == 0 {
		return nil
	}
	for began := time.Now(); ; sleep(ctx, 250*time.Millisecond) {
		// Asked and not watched: a watch may not have heard of the last pod yet.
		list, err := l.cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: labelManaged + "=" + managed})
		if err != nil {
			return l.fail("look who has the volume", err)
		}
		i := slices.IndexFunc(list.Items, func(p corev1.Pod) bool {
			return holding(&p) && (own == nil || !metav1.IsControlledBy(&p, own)) && slices.ContainsFunc(claims(&p), func(c string) bool { return mine[c] })
		})
		if i < 0 {
			return nil
		}
		p := &list.Items[i]
		if time.Since(began) > l.cfg.requestTimeout()+time.Duration(ptr.Deref(p.Spec.TerminationGracePeriodSeconds, 30))*time.Second {
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("the pod %s still has the volume and may write it, so Kild starts no second one. It should have ended by now. Look at it: kubectl -n %s get pod %s -o wide. If its node is really off: kubectl delete node %s", p.Name, ns, p.Name, p.Spec.NodeName))
		}
	}
}

// holding reports whether a pod may have a process that runs.
func holding(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodRunning || p.Status.Phase == corev1.PodPending && p.Spec.NodeName != ""
}

func random() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// replace removes a Job so that its name is free. Its pod may go on for a while.
func (l *live) replace(ctx context.Context, j *batchv1.Job) error {
	jobs := l.cs.BatchV1().Jobs(j.Namespace)
	if err := jobs.Delete(ctx, j.Name, only(j)); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return l.fail("remove the old workload", err)
	}
	for began := time.Now(); ; sleep(ctx, 200*time.Millisecond) {
		x, err := jobs.Get(ctx, j.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || err == nil && x.UID != j.UID {
			return nil
		}
		if err != nil {
			return l.fail("wait for the old workload to end", err)
		}
		if time.Since(began) > l.cfg.requestTimeout() {
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("the cluster does not let go of the old Job of this workload, so no new one can take its name. Look what holds it (finalizers): kubectl -n %s get job %s -o yaml", j.Namespace, j.Name))
		}
	}
}

// claimsOf finds the claims of a workload's volumes, and holds each against the lease the core was given (docs/05 "Volumes").
func (l *live) claimsOf(ctx context.Context, ns string, s *containerv1.WorkloadSpec) (map[string]string, error) {
	out := map[string]string{}
	for _, m := range s.Mounts {
		name := claimName(m.VolumeId)
		c, err := l.cs.CoreV1().PersistentVolumeClaims(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, l.fail("look for the volume "+m.VolumeId, err)
		}
		if err != nil || !ours(c) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the volume %s has no claim in the namespace %s. A service in a cluster needs the cluster's volume driver too: set deploy.instance.v to the Kubernetes volumes component (v/csi) where deploy.instance.c names this one. If it has it, both components must have the same cluster and the same Namespace prefix (%s)", m.VolumeId, ns, l.cfg.NamespacePrefix))
		}
		if v, err := readMeta(c); err != nil || v.Lease == nil || v.Lease.WorkloadID != s.WorkloadId || v.Lease.Generation != m.LeaseGeneration {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the volume %s is not leased to this workload any more: another one took it over. Deploy again", m.VolumeId))
		}
		out[m.VolumeId] = name
	}
	return out, nil
}

// ---- Stop, Signal, Delete ----

func (l *live) patchJob(ctx context.Context, j *batchv1.Job, doc string) error {
	_, err := l.cs.BatchV1().Jobs(j.Namespace).Patch(ctx, j.Name, types.MergePatchType, []byte(doc), metav1.PatchOptions{FieldManager: l.cfg.FieldManager})
	return err
}

// Stop ends the process and keeps the pod, with its exit code and output. A Job
// has no such thing: suspending it deletes the pod. A pod has one, a deadline,
// and setting it to a second from its start ends the process the ordinary way,
// with the grace period of the spec.
func (b *backend) Stop(ctx context.Context, req *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	l, err := b.live()
	if err != nil {
		return nil, err
	}
	h := req.Msg.Handle
	defer b.lock(h)()
	if ns, _, ok := splitHandle(h); ok {
		if err := l.settled(ctx, ns); err != nil {
			return nil, err
		}
	}
	j, w, err := l.job(h)
	if err != nil {
		return nil, err
	}
	_ = l.loadSpecs(ctx, j.Namespace, []*batchv1.Job{j}) // only the answer would miss it
	now := func() *containerv1.Workload { return l.withSpec(l.workload(j, w), j) }
	x := now()
	if x.State == exited || x.State == failed {
		return connect.NewResponse(&containerv1.StopResponse{Workload: x}), nil
	}
	suspend := ""
	pod := pick(podsOf(j, w))
	if pod == nil || appStatus(pod) == nil || appStatus(pod).State.Running == nil {
		suspend = `,"spec":{"suspend":true}` // nothing runs yet, and nothing shall
	}
	if err := l.patchJob(ctx, j, `{"metadata":{"annotations":{"`+annStop+`":"`+time.Now().UTC().Format(time.RFC3339)+`"}}`+suspend+`}`); err != nil {
		return nil, l.fail("stop the workload", err)
	}
	pods := l.cs.CoreV1().Pods(j.Namespace)
	if suspend == "" {
		if _, err := pods.Patch(ctx, pod.Name, types.MergePatchType, []byte(`{"spec":{"activeDeadlineSeconds":1}}`), metav1.PatchOptions{FieldManager: l.cfg.FieldManager}); err != nil && !apierrors.IsNotFound(err) {
			return nil, l.fail("stop the workload", err)
		}
	}
	grace := stopGrace(x.Spec, l.cfg, req.Msg.GracePeriodMs)
	asked, forced := time.Now(), false
	for !done(ctx) {
		if cur, _, err := l.job(h); err == nil {
			j = cur
		}
		if x = now(); x.State == exited || x.State == failed || time.Since(asked) > grace+l.cfg.stuck() {
			break
		}
		// The pod's own grace period cannot be changed: a shorter one is kept by removing the pod.
		if !forced && suspend == "" && time.Since(asked) > grace+2*time.Second {
			forced = true
			if req.Msg.GracePeriodMs > 0 {
				opt := only(pod)
				opt.GracePeriodSeconds = ptr.To(int64(1))
				_ = pods.Delete(ctx, pod.Name, opt)
			}
		}
		sleep(ctx, 100*time.Millisecond)
	}
	return connect.NewResponse(&containerv1.StopResponse{Workload: x}), nil
}

func (b *backend) Signal(ctx context.Context, req *connect.Request[containerv1.SignalRequest]) (*connect.Response[containerv1.SignalResponse], error) {
	l, err := b.live()
	if err != nil {
		return nil, err
	}
	sig := strings.TrimPrefix(req.Msg.Signal, "SIG")
	if !signalPattern.MatchString(req.Msg.Signal) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unknown signal %q (use a name like SIGTERM or a number)", req.Msg.Signal))
	}
	pod, err := l.runningPod(req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	if sig == "KILL" || sig == "9" { // the first process of a pod ignores it from inside
		opt := only(pod)
		opt.GracePeriodSeconds = ptr.To(int64(1))
		if err := l.cs.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, opt); err != nil {
			return nil, l.fail("end the workload", err)
		}
		return connect.NewResponse(&containerv1.SignalResponse{}), nil
	}
	if out, err := l.run(ctx, pod, "kill -s "+sig+" 1"); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the signal could not be sent: %w (%s). The image needs a shell for it", err, clip(out, 200)))
	}
	return connect.NewResponse(&containerv1.SignalResponse{}), nil
}

func (b *backend) Delete(ctx context.Context, req *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	l, err := b.live()
	if err != nil {
		return nil, err
	}
	h := req.Msg.Handle
	defer b.lock(h)()
	if err := l.remove(ctx, h); err != nil {
		if connect.CodeOf(err) == connect.CodeUnavailable {
			l.mu.Lock()
			l.pending[h] = time.Now()
			l.mu.Unlock()
		}
		return nil, err
	}
	return connect.NewResponse(&containerv1.DeleteResponse{}), nil
}

func (l *live) remove(ctx context.Context, h string) error {
	j, err := l.toRemove(ctx, h)
	if j == nil {
		return err
	}
	return l.drop(ctx, j)
}

// toRemove asks the cluster for the Job of a workload: none when it is gone.
func (l *live) toRemove(ctx context.Context, h string) (*batchv1.Job, error) {
	if err := l.lost(); err != nil {
		return nil, err
	}
	ns, name, ok := splitHandle(h)
	if !ok {
		return nil, nil
	}
	j, err := l.cs.BatchV1().Jobs(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, l.fail("remove the workload", err)
	case !l.mine(j):
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the Job %s in %s was not made by this Kild, so it is not removed", name, ns))
	}
	return j, nil
}

// drop removes this very Job, and not one that was started under its name since.
func (l *live) drop(ctx context.Context, j *batchv1.Job) error {
	if err := l.cs.BatchV1().Jobs(j.Namespace).Delete(ctx, j.Name, only(j)); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return l.fail("remove the workload", err)
	}
	l.mu.Lock()
	l.gone[handleOf(j.Namespace, j.Name)] = j.UID
	l.mu.Unlock()
	return nil
}

// catchUp does the deletions that were asked for while the cluster was away.
// The core repeats them too, but not for ever.
func (l *live) catchUp(ctx context.Context) {
	l.mu.Lock()
	todo := keys(l.pending)
	l.mu.Unlock()
	for _, h := range todo {
		j, err := l.toRemove(ctx, h)
		l.mu.Lock()
		_, still := l.pending[h]
		l.mu.Unlock()
		if !still { // an Apply took the name since, and j may be what it started
			continue
		}
		if j != nil {
			err = l.drop(ctx, j)
		}
		if connect.CodeOf(err) == connect.CodeUnavailable || done(ctx) {
			return
		}
		l.mu.Lock()
		delete(l.pending, h)
		l.mu.Unlock()
		if err != nil {
			l.log.Warn("could not remove " + h + ", which was waiting for the cluster to answer: " + err.Error())
			continue
		}
		l.log.Info("removed " + h + ", which was waiting for the cluster to answer")
	}
}

// ---- List, Watch ----

func (b *backend) List(ctx context.Context, req *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	l, err := b.live()
	if err != nil {
		return nil, err
	}
	out, err := l.list(ctx, req.Msg.Labels)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&containerv1.ListResponse{Workloads: out}), nil
}

func (b *backend) Recover(ctx context.Context, _ *connect.Request[containerv1.RecoverRequest]) (*connect.Response[containerv1.RecoverResponse], error) {
	l, err := b.live()
	if err != nil {
		return nil, err
	}
	out, err := l.list(ctx, nil)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&containerv1.RecoverResponse{Workloads: out}), nil
}

func (b *backend) Watch(ctx context.Context, req *connect.Request[containerv1.WatchRequest], stream *connect.ServerStream[containerv1.WatchResponse]) error {
	l, err := b.live()
	if err != nil {
		return err
	}
	ch := make(chan event, 1024)
	b.mu.Lock()
	b.subs[ch] = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}()
	want := func(h string) bool { return len(req.Msg.Handles) == 0 || slices.Contains(req.Msg.Handles, h) }
	if req.Msg.IncludeCurrent {
		all, err := l.list(ctx, nil)
		if err != nil {
			return err
		}
		for _, w := range all {
			if want(w.Handle) {
				if err := stream.Send(&containerv1.WatchResponse{Type: containerv1.EventType_EVENT_TYPE_STATE, Workload: w, TimeMs: time.Now().UnixMilli()}); err != nil {
					return err
				}
			}
		}
	} else if err := stream.Send(nil); err != nil { // headers: the caller is subscribed
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case e, ok := <-ch:
			if !ok {
				return connect.NewError(connect.CodeResourceExhausted, errors.New("this watch fell behind: ask again with include_current"))
			}
			if !want(e.w.Handle) {
				continue
			}
			w := e.w
			if l, err := b.live(); err == nil { // the spec too, as in List
				if j, _, err := l.job(w.Handle); err == nil {
					w = l.withSpec(w, j)
				}
			}
			if err := stream.Send(&containerv1.WatchResponse{Type: e.t, Workload: w, TimeMs: e.at.UnixMilli()}); err != nil {
				return err
			}
		}
	}
}
