package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applycore "k8s.io/client-go/applyconfigurations/core/v1"
	applymeta "k8s.io/client-go/applyconfigurations/meta/v1"
	applynet "k8s.io/client-go/applyconfigurations/networking/v1"
	"k8s.io/client-go/informers"
	batchlist "k8s.io/client-go/listers/batch/v1"
	corelist "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// live is the running view of one cluster: watches on the Jobs and pods of
// every namespace with this Kild's label, and what was seen of each workload.
type live struct {
	*cluster
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	emit   func(t containerv1.EventType, w *containerv1.Workload)

	mu      sync.Mutex
	found   bool      // the namespaces were listed once
	asked   time.Time // since when they could have been: the cluster answers since then
	watch   map[string]*watched
	ready   map[string]bool // namespaces whose shared objects are in place
	specs   map[types.UID]*containerv1.WorkloadSpec
	seen    map[string]*memory
	gone    map[string]types.UID // deleted, though the watch may not know yet
	pending map[string]time.Time // deletions asked for while the cluster was away
	nodes_  nodes
	nodesAt time.Time
}

type watched struct {
	jobs   batchlist.JobNamespaceLister
	pods   corelist.PodNamespaceLister
	synced func() bool
	since  time.Time // when it began
	wanted time.Time // when somebody last asked for it
	stop   context.CancelFunc
}

// memory is what the cluster forgets: when a pull first failed, what an event said, how a pod ended that is gone.
type memory struct {
	uid       types.UID
	last      *containerv1.Workload
	pullSince time.Time
	why       string
	whyAt     time.Time
}

const tick = 2 * time.Second

func newLive(k *cluster, emit func(containerv1.EventType, *containerv1.Workload)) *live {
	ctx, cancel := context.WithCancel(context.Background())
	return &live{cluster: k, ctx: ctx, cancel: cancel, emit: emit, asked: time.Now(), watch: map[string]*watched{}, ready: map[string]bool{},
		specs: map[types.UID]*containerv1.WorkloadSpec{}, seen: map[string]*memory{}, gone: map[string]types.UID{}, pending: map[string]time.Time{}}
}

func (l *live) start() {
	l.wg.Go(l.loop)
}

func (l *live) close() {
	l.cancel()
	l.wg.Wait()
}

// loop asks whether the cluster is there, and while it is keeps everything else going.
func (l *live) loop() {
	var checked, synced time.Time
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		if time.Since(checked) >= time.Duration(max(1, l.cfg.CheckSeconds))*time.Second {
			_, _ = l.ping(l.ctx) // kept, and said, by ping
			checked = time.Now()
		}
		if l.lost() == nil {
			if !l.discovered() {
				if err := l.discover(l.ctx); err != nil && !done(l.ctx) {
					l.log.Warn("cannot look at the cluster yet: " + err.Error())
				}
			}
			l.catchUp(l.ctx)
			l.look(l.ctx)
			if l.discovered() && time.Since(synced) >= time.Duration(max(1, l.cfg.ResyncMinutes))*time.Minute {
				l.resync(l.ctx)
				synced = time.Now()
			}
		} else {
			l.mu.Lock()
			l.asked = time.Now()
			l.mu.Unlock()
		}
		select {
		case <-l.ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (l *live) discovered() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.found
}

// discover starts a watch in every namespace that has workloads of this component.
func (l *live) discover(ctx context.Context) error {
	list, err := l.spaces(ctx, map[string]string{labelInstance: l.id})
	if err != nil {
		return err
	}
	for i := range list {
		if list[i].DeletionTimestamp == nil {
			l.follow(list[i].Name)
		}
	}
	l.mu.Lock()
	l.found = true
	l.mu.Unlock()
	return nil
}

func (l *live) follow(ns string) *watched {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if w := l.watch[ns]; w != nil {
		w.wanted = now
		return w
	}
	ctx, cancel := context.WithCancel(l.ctx)
	f := informers.NewSharedInformerFactoryWithOptions(l.long, 0, informers.WithNamespace(ns),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = selector(l.labels()) }))
	jobs, pods := f.Batch().V1().Jobs(), f.Core().V1().Pods()
	on := func(o any) {
		if d, ok := o.(cache.DeletedFinalStateUnknown); ok {
			o = d.Obj
		}
		switch x := o.(type) {
		case *batchv1.Job:
			l.changed(ns, x.Name)
		case *corev1.Pod:
			l.changed(ns, x.Labels[labelWorkload])
		}
	}
	h := cache.ResourceEventHandlerFuncs{AddFunc: on, UpdateFunc: func(_, o any) { on(o) }, DeleteFunc: on}
	_, _ = jobs.Informer().AddEventHandler(h)
	_, _ = pods.Informer().AddEventHandler(h)
	// Failing watches are retried by the informers; ping says once what is wrong.
	quiet := func(context.Context, *cache.Reflector, error) {}
	_ = jobs.Informer().SetWatchErrorHandlerWithContext(quiet)
	_ = pods.Informer().SetWatchErrorHandlerWithContext(quiet)
	w := &watched{jobs: jobs.Lister().Jobs(ns), pods: pods.Lister().Pods(ns), since: now, wanted: now, stop: cancel,
		synced: func() bool { return jobs.Informer().HasSynced() && pods.Informer().HasSynced() }}
	f.Start(ctx.Done())
	l.watch[ns] = w
	return w
}

// unfollow ends the watch of a namespace, but not one that somebody asked for since a time (zero: whatever).
func (l *live) unfollow(ns string, since time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w := l.watch[ns]; w != nil {
		if !since.IsZero() && !w.wanted.Before(since) {
			return
		}
		w.stop()
		delete(l.watch, ns)
	}
	delete(l.ready, ns)
	for h, m := range l.seen {
		if strings.HasPrefix(h, ns+".") {
			delete(l.specs, m.uid)
			delete(l.seen, h)
			delete(l.gone, h)
		}
	}
}

// settled waits until the watch of a namespace has its first list, or with none given every watch: an answer
// without one would look as if everything there had ended. The time for it counts from the start of the
// watch, not of the call. So one namespace that Kild may not read fails each call at once, and the core,
// which asks its backends in turn, does not stand still for it.
func (l *live) settled(ctx context.Context, only ...string) error {
	for ; ; sleep(ctx, 50*time.Millisecond) {
		if err := l.lost(); err != nil {
			return err
		}
		late, behind := done(ctx), []string(nil)
		wait := func(what string, since time.Time) {
			behind = append(behind, what)
			late = late || time.Since(since) > l.cfg.requestTimeout()
		}
		l.mu.Lock()
		if !l.found && (len(only) == 0 || l.watch[only[0]] == nil) {
			wait("it", l.asked)
		}
		for _, ns := range keys(l.watch) {
			if w := l.watch[ns]; (len(only) == 0 || slices.Contains(only, ns)) && !w.synced() {
				wait(ns, w.since)
			}
		}
		l.mu.Unlock()
		if behind == nil {
			return nil
		}
		if late {
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("the cluster answers, but Kild could not list what runs in %s. Press Test connection on the Kubernetes component: a right may be missing", strings.Join(behind, ", ")))
		}
	}
}

// ---- workloads ----

// mineIn are the Jobs of a namespace that count: this Kild's, and not deleted.
func (l *live) mineIn(ns string, w *watched) []*batchv1.Job {
	all, _ := w.jobs.List(k8slabels.Everything())
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(all, func(j *batchv1.Job) bool {
		return !l.mine(j) || j.DeletionTimestamp != nil || l.gone[handleOf(ns, j.Name)] == j.UID
	})
}

func (l *live) job(handle string) (*batchv1.Job, *watched, error) {
	ns, name, ok := splitHandle(handle)
	l.mu.Lock()
	w, uid := l.watch[ns], l.gone[handle]
	l.mu.Unlock()
	if ok && w != nil {
		if j, err := w.jobs.Get(name); err == nil && l.mine(j) && j.UID != uid && j.DeletionTimestamp == nil {
			return j, w, nil
		}
	}
	if err := l.lost(); err != nil {
		return nil, nil, err
	}
	return nil, nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("the cluster has no workload %s", handle))
}

func podsOf(j *batchv1.Job, w *watched) (out []*corev1.Pod) {
	all, _ := w.pods.List(k8slabels.SelectorFromSet(k8slabels.Set{labelWorkload: j.Name}))
	for _, p := range all {
		if metav1.IsControlledBy(p, j) { // a pod of an earlier Job of the same name may still be going
			out = append(out, p)
		}
	}
	return out
}

// workload is a Job's state now, with what was remembered of it.
func (l *live) workload(j *batchv1.Job, w *watched) *containerv1.Workload {
	h, now := handleOf(j.Namespace, j.Name), time.Now()
	pods := podsOf(j, w)
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.seen[h]
	if m == nil || m.uid != j.UID {
		m = &memory{uid: j.UID}
		l.seen[h] = m
	}
	out := describe(sight{job: j, pods: pods, why: m.why, pullSince: m.pullSince, cfg: l.cfg, now: now})
	if len(pods) == 0 && m.last != nil && m.last.State == exited && out.State == exited { // the ended pod was tidied away since
		out = m.last
	}
	if out.Pull.GetError() == "" {
		m.pullSince = time.Time{}
	} else if m.pullSince.IsZero() {
		m.pullSince = now
	}
	return out
}

// changed compares a workload with what was last said of it, and says what is new.
func (l *live) changed(ns, name string) {
	h := handleOf(ns, name)
	l.mu.Lock()
	w := l.watch[ns]
	l.mu.Unlock()
	if w == nil || name == "" {
		return
	}
	j, err := w.jobs.Get(name)
	if err != nil || !l.mine(j) {
		l.mu.Lock()
		m := l.seen[h]
		delete(l.seen, h)
		delete(l.gone, h)
		if m != nil {
			delete(l.specs, m.uid)
		}
		l.mu.Unlock()
		if m != nil && m.last != nil {
			l.emit(containerv1.EventType_EVENT_TYPE_DELETED, m.last)
		}
		return
	}
	now := l.workload(j, w)
	l.mu.Lock()
	m := l.seen[h]
	if m == nil || m.uid != j.UID {
		l.mu.Unlock()
		return
	}
	was := m.last
	m.last = now
	l.mu.Unlock()
	switch {
	case was == nil:
		l.emit(containerv1.EventType_EVENT_TYPE_STATE, now)
	case was.State != now.State && now.OomKilled:
		l.emit(containerv1.EventType_EVENT_TYPE_OOM, now)
	case was.State != now.State && (now.State == exited || now.State == failed):
		l.emit(containerv1.EventType_EVENT_TYPE_EXITED, now)
	case was.State != now.State || was.Message != now.Message || was.StartedAtMs != now.StartedAtMs:
		l.emit(containerv1.EventType_EVENT_TYPE_STATE, now)
	case was.Health != now.Health:
		l.emit(containerv1.EventType_EVENT_TYPE_HEALTH, now)
	}
}

// look goes over the workloads that are not settled: a refused pod is only
// told by an event of its Job, and patience with a pull ends without any change.
func (l *live) look(ctx context.Context) {
	l.mu.Lock()
	spaces := maps.Clone(l.watch)
	l.mu.Unlock()
	for ns, w := range spaces {
		for _, j := range l.mineIn(ns, w) {
			if _, ended, _ := jobDone(j); ended {
				if l.taken(j, l.workload(j, w)) {
					_ = l.remove(ctx, handleOf(ns, j.Name)) // else on the next look
				}
				continue
			}
			if ptr.Deref(j.Spec.Suspend, false) {
				continue
			}
			if x := l.workload(j, w); waiting(x) {
				l.ask(ctx, j, podsOf(j, w))
				l.changed(ns, j.Name)
			}
		}
	}
}

func (l *live) taken(j *batchv1.Job, w *containerv1.Workload) bool {
	labels := map[string]string{}
	_ = json.Unmarshal([]byte(j.Annotations[annLabels]), &labels)
	return taken(w, labels)
}

const askEvery = 5 * time.Second

// ask reads the events about a workload that does not get going.
func (l *live) ask(ctx context.Context, j *batchv1.Job, pods []*corev1.Pod) {
	p := pick(pods)
	if p != nil && appStatus(p) != nil && appStatus(p).State.Running != nil {
		return
	}
	h := handleOf(j.Namespace, j.Name)
	l.mu.Lock()
	m := l.seen[h]
	ok := m != nil && m.uid == j.UID && time.Since(m.whyAt) > askEvery && time.Since(j.CreationTimestamp.Time) > tick
	if ok {
		m.whyAt = time.Now()
	}
	l.mu.Unlock()
	if !ok {
		return
	}
	names, reasons := map[string]bool{j.Name: true}, []string{"FailedCreate"}
	if p != nil {
		reasons = []string{"ProvisioningFailed", "FailedMount", "FailedAttachVolume", "FailedCreatePodSandBox"}
		names = map[string]bool{p.Name: true}
		for _, c := range claims(p) {
			names[c] = true
		}
	}
	list, err := l.cs.CoreV1().Events(j.Namespace).List(ctx, metav1.ListOptions{FieldSelector: "type=" + corev1.EventTypeWarning})
	if err != nil {
		return
	}
	var why string
	var at time.Time
	for i := range list.Items {
		e := &list.Items[i]
		t := e.LastTimestamp.Time
		if t.IsZero() {
			t = e.CreationTimestamp.Time
		}
		if names[e.InvolvedObject.Name] && slices.Contains(reasons, e.Reason) && !t.Before(j.CreationTimestamp.Time) && !t.Before(at) {
			why, at = clip(e.Message, 600), t
		}
	}
	l.mu.Lock()
	if m := l.seen[h]; m != nil && m.uid == j.UID {
		m.why = why
	}
	l.mu.Unlock()
}

// ---- specs ----

// loadSpecs reads the specs the memory misses, one request a namespace.
func (l *live) loadSpecs(ctx context.Context, ns string, jobs []*batchv1.Job) error {
	l.mu.Lock()
	missing := map[string]types.UID{}
	for _, j := range jobs {
		if l.specs[j.UID] == nil {
			missing[j.Annotations[annSecret]] = j.UID
		}
	}
	l.mu.Unlock()
	if len(missing) == 0 {
		return nil
	}
	list, err := l.cs.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{LabelSelector: selector(l.labels())})
	if err != nil {
		return l.fail("read the workloads of "+ns, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range list.Items {
		if uid := missing[list.Items[i].Name]; uid != "" {
			if s, err := unpack(list.Items[i].Data); err == nil {
				l.specs[uid] = s
			}
		}
	}
	return nil
}

func (l *live) withSpec(w *containerv1.Workload, j *batchv1.Job) *containerv1.Workload {
	l.mu.Lock()
	s := l.specs[j.UID]
	l.mu.Unlock()
	out := &containerv1.Workload{Handle: w.Handle, WorkloadId: w.WorkloadId, State: w.State, Health: w.Health, ExitCode: w.ExitCode, OomKilled: w.OomKilled, Message: w.Message,
		CreatedAtMs: w.CreatedAtMs, StartedAtMs: w.StartedAtMs, FinishedAtMs: w.FinishedAtMs, Pull: w.Pull, Spec: s}
	if s == nil { // somebody deleted its Secret: it runs on, and the core must still know whose it is
		out.Spec = &containerv1.WorkloadSpec{WorkloadId: w.WorkloadId, Image: &containerv1.Image{Ref: j.Spec.Template.Spec.Containers[0].Image}, RuntimeHints: map[string]string{hintLost: "1"}}
		_ = json.Unmarshal([]byte(j.Annotations[annLabels]), &out.Spec.Labels)
		if out.Message == "" {
			out.Message = "Its Secret was removed from the cluster, not by Kild: redeploy it before its pod has to start again"
		}
	}
	out.User = out.Spec.GetProcess().GetUser()
	return out
}

func (l *live) list(ctx context.Context, want map[string]string) ([]*containerv1.Workload, error) {
	if err := l.settled(ctx); err != nil {
		return nil, err
	}
	l.mu.Lock()
	spaces := maps.Clone(l.watch)
	l.mu.Unlock()
	var out []*containerv1.Workload
	for _, ns := range keys(spaces) {
		jobs := l.mineIn(ns, spaces[ns])
		if err := l.loadSpecs(ctx, ns, jobs); err != nil {
			return nil, err
		}
		for _, j := range jobs {
			w := l.withSpec(l.workload(j, spaces[ns]), j)
			if !taken(w, w.Spec.Labels) && matches(w.Spec.Labels, want) {
				out = append(out, w)
			}
		}
	}
	return out, nil
}

func matches(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

// ---- what a namespace holds for all of its workloads ----

// prepare applies the shared objects: once for a namespace, and again on every resync.
func (l *live) prepare(ctx context.Context, ns string) error {
	l.mu.Lock()
	ok := l.ready[ns]
	l.mu.Unlock()
	if ok {
		return nil
	}
	opt := metav1.ApplyOptions{FieldManager: l.cfg.FieldManager, Force: l.cfg.OnDrift == overwrite}
	in := func(what string) string { return what + " of " + ns }
	own := map[string]string{labelManaged: managed}
	space := applycore.Namespace(ns).WithLabels(map[string]string{labelInstance: l.id, labelSecurity: l.cfg.level()})
	_, err := l.cs.CoreV1().Namespaces().Apply(ctx, space, opt)
	if l.itself(err) { // the volumes component made it
		_, err = l.cs.CoreV1().Namespaces().Apply(ctx, space, metav1.ApplyOptions{FieldManager: l.cfg.FieldManager, Force: true})
	}
	if err := l.shared("the namespace "+ns, err); err != nil {
		return err
	}
	svc := applycore.Service(names, ns).WithLabels(own).WithSpec(applycore.ServiceSpec().WithClusterIP(corev1.ClusterIPNone).WithSelector(own))
	if err := put(ctx, l.cluster, in("the names (service "+names+")"), names, l.cs.CoreV1().Services(ns), svc.WithAnnotations(made(svc))); err != nil {
		return err
	}
	if l.cfg.NetworkPolicy {
		p := applynet.NetworkPolicy(policyName, ns).WithLabels(own).WithSpec(
			applynet.NetworkPolicySpec().WithPodSelector(applymeta.LabelSelector()).WithPolicyTypes(networkingv1.PolicyTypeIngress).
				WithIngress(applynet.NetworkPolicyIngressRule().WithFrom(applynet.NetworkPolicyPeer().WithPodSelector(applymeta.LabelSelector()))))
		if err := put(ctx, l.cluster, in("the network policy"), policyName, l.cs.NetworkingV1().NetworkPolicies(ns), p.WithAnnotations(made(p))); err != nil {
			return err
		}
	} else if p, err := l.cs.NetworkingV1().NetworkPolicies(ns).Get(ctx, policyName, metav1.GetOptions{}); err == nil && ours(p) {
		if err := l.cs.NetworkingV1().NetworkPolicies(ns).Delete(ctx, p.Name, only(p)); err != nil && !apierrors.IsNotFound(err) {
			return l.fail("remove the network policy", err)
		}
	}
	if _, doc, err := l.cfg.logins(); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	} else if doc != nil {
		_, err = l.cs.CoreV1().Secrets(ns).Apply(ctx, applycore.Secret(pullSecret, ns).WithLabels(own).WithType(corev1.SecretTypeDockerConfigJson).
			WithData(map[string][]byte{corev1.DockerConfigJsonKey: doc}), opt)
		if err := l.shared(in("the registry logins (secret "+pullSecret+")"), err); err != nil {
			return err
		}
	} else if s, err := l.cs.CoreV1().Secrets(ns).Get(ctx, pullSecret, metav1.GetOptions{}); err == nil && ours(s) {
		if err := l.cs.CoreV1().Secrets(ns).Delete(ctx, s.Name, only(s)); err != nil && !apierrors.IsNotFound(err) {
			return l.fail("remove the registry logins", err)
		}
	}
	l.mu.Lock()
	l.ready[ns] = true
	l.mu.Unlock()
	return nil
}

// only deletes this very object, not one that took its name since it was looked at.
func only(o metav1.Object) metav1.DeleteOptions {
	uid := o.GetUID()
	return metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}, PropagationPolicy: ptr.To(metav1.DeletePropagationBackground)}
}

// resync puts back what disappeared, looks for drift, and removes namespaces nobody needs.
func (l *live) resync(ctx context.Context) {
	asked := time.Now() // what a deployment makes from here on may be missing in the list, and must stay
	list, err := l.spaces(ctx, map[string]string{labelInstance: l.id})
	if err != nil {
		if !done(ctx) {
			l.log.Warn("cannot compare with the cluster: " + err.Error())
		}
		return
	}
	there := map[string]bool{}
	for i := range list {
		ns := &list[i]
		there[ns.Name] = true
		if ns.DeletionTimestamp != nil {
			l.unfollow(ns.Name, asked)
			l.unbind(ns.Name)
			continue
		}
		msg := ""
		removed, err := l.sweep(ctx, ns)
		if err == nil && !removed {
			l.mu.Lock()
			delete(l.ready, ns.Name)
			l.mu.Unlock()
			l.unbind(ns.Name)
			if _, err = l.space(ctx, ns.Labels[labelEnvironment], false); err == nil {
				l.follow(ns.Name)
				err = l.prepare(ctx, ns.Name)
			}
		}
		if err != nil {
			msg = err.Error()
		}
		l.cluster.mu.Lock()
		was := l.failed[ns.Name]
		delete(l.failed, ns.Name)
		if msg != "" {
			l.failed[ns.Name] = msg
		}
		l.cluster.mu.Unlock()
		if msg != "" && msg != was && !done(ctx) {
			l.log.Warn("the namespace " + ns.Name + ": " + msg)
		}
	}
	followed := func() []string {
		l.mu.Lock()
		defer l.mu.Unlock()
		return keys(l.watch)
	}
	for _, ns := range followed() {
		if !there[ns] { // deleted outside Kild: its workloads are gone, and the watches say so before they end
			l.unfollow(ns, asked)
			l.unbind(ns)
		}
	}
	for _, ns := range followed() {
		there[ns] = true
	}
	l.cluster.mu.Lock()
	for _, m := range []map[string]string{l.failed, l.drift} { // both end with the namespace's name
		maps.DeleteFunc(m, func(what, _ string) bool { return !there[what[strings.LastIndexByte(what, ' ')+1:]] })
	}
	l.cluster.mu.Unlock()
}

// sweep deletes a namespace that has been empty for the grace period. Empty is
// taken strictly: a volume, or anything somebody else put there, keeps it.
func (l *live) sweep(ctx context.Context, ns *corev1.Namespace) (removed bool, err error) {
	if !l.mine(ns) || ns.Labels[labelEnvironment] == "" || !strings.HasPrefix(ns.Name, l.cfg.NamespacePrefix) {
		return false, nil
	}
	what, err := l.holds(ctx, ns.Name)
	if err != nil {
		return false, err
	}
	since, _ := strconv.ParseInt(ns.Annotations[annEmpty], 10, 64)
	switch {
	case what != "" && since != 0:
		return false, l.markEmpty(ctx, ns.Name, nil)
	case what != "":
		return false, nil
	case since == 0:
		return false, l.markEmpty(ctx, ns.Name, strconv.FormatInt(time.Now().Unix(), 10))
	case time.Since(time.Unix(since, 0)) < time.Duration(l.cfg.NamespaceMinutes)*time.Minute:
		return false, nil
	}
	// The version it was read at: whoever puts something in takes the mark off first, which keeps it.
	opt := only(ns)
	opt.Preconditions.ResourceVersion = ptr.To(ns.ResourceVersion)
	err = l.cs.CoreV1().Namespaces().Delete(ctx, ns.Name, opt)
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, l.fail("remove the empty namespace "+ns.Name, err)
	}
	l.log.Info("removed the namespace " + ns.Name + ": nothing was in it")
	l.unfollow(ns.Name, time.Time{})
	l.unbind(ns.Name)
	return true, nil
}

// holds names the first thing in a namespace that is not one of Kild's shared objects, "" when there is none.
func (l *live) holds(ctx context.Context, ns string) (string, error) {
	c, opt := l.cs, metav1.ListOptions{Limit: 20}
	for _, q := range []struct {
		kind string
		list func() (runtime.Object, error)
	}{
		{"job", func() (runtime.Object, error) { return c.BatchV1().Jobs(ns).List(ctx, opt) }},
		{"pod", func() (runtime.Object, error) { return c.CoreV1().Pods(ns).List(ctx, opt) }},
		{"volume claim", func() (runtime.Object, error) { return c.CoreV1().PersistentVolumeClaims(ns).List(ctx, opt) }},
		{"deployment", func() (runtime.Object, error) { return c.AppsV1().Deployments(ns).List(ctx, opt) }},
		{"statefulset", func() (runtime.Object, error) { return c.AppsV1().StatefulSets(ns).List(ctx, opt) }},
		{"daemonset", func() (runtime.Object, error) { return c.AppsV1().DaemonSets(ns).List(ctx, opt) }},
		{"cron job", func() (runtime.Object, error) { return c.BatchV1().CronJobs(ns).List(ctx, opt) }},
		{"ingress", func() (runtime.Object, error) { return c.NetworkingV1().Ingresses(ns).List(ctx, opt) }},
		{"snapshot", func() (runtime.Object, error) {
			list, err := l.dyn.Resource(snapshotGVR).Namespace(ns).List(ctx, opt)
			if apierrors.IsNotFound(err) { // the cluster has no such thing
				return &corev1.PodList{}, nil
			}
			return list, err
		}},
		{"service", func() (runtime.Object, error) { return c.CoreV1().Services(ns).List(ctx, opt) }},
		{"secret", func() (runtime.Object, error) { return c.CoreV1().Secrets(ns).List(ctx, opt) }},
		{"configmap", func() (runtime.Object, error) { return c.CoreV1().ConfigMaps(ns).List(ctx, opt) }},
	} {
		list, err := q.list()
		if err != nil {
			return "", l.fail("look what is in "+ns, err)
		}
		items, err := meta.ExtractList(list)
		if err != nil {
			return "", err
		}
		for _, x := range items {
			o, err := meta.Accessor(x)
			if err != nil {
				return "", err
			}
			name := o.GetName()
			switch q.kind {
			case "service", "secret":
				if ours(o) {
					continue
				}
			case "configmap": // every namespace gets these from the cluster itself
				if name == "kube-root-ca.crt" || name == "openshift-service-ca.crt" || name == "istio-ca-root-cert" {
					continue
				}
			}
			return q.kind + " " + name, nil
		}
	}
	return "", nil
}
