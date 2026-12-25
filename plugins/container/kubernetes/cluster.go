package kubernetes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	applyrbac "k8s.io/client-go/applyconfigurations/rbac/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

// Labels and annotations. Only an object with labelManaged is ever changed or
// deleted, and a workload or a claim only when labelInstance is this component
// too: two Kilds may share a cluster, and neither may tidy up the other.
const (
	labelManaged     = "app.kubernetes.io/managed-by"
	managed          = "kild"
	labelInstance    = "kild.dev/instance"
	labelEnvironment = "kild.dev/environment"
	labelWorkload    = "kild.dev/workload"
	labelSecurity    = "pod-security.kubernetes.io/enforce"

	coreEnvironment = "kild.environment" // the core's label (core/deploy)
	noEnvironment   = "shared"           // what has no environment

	rootless  = "restricted"
	overwrite = "overwrite"
)

// cluster is one connection, shared by nothing: every Configure makes a new one.
type cluster struct {
	cfg  Config
	conn *connection
	cs   kubernetes.Interface
	dyn  dynamic.Interface
	long kubernetes.Interface // cs without its time limit: for watches, logs, commands and forwards
	id   string               // the component's id
	log  *slog.Logger
	// What the typed client cannot do; tests put their own here.
	exec func(ctx context.Context, p *corev1.Pod, o *corev1.PodExecOptions, s remotecommand.StreamOptions) error
	raw  func(ctx context.Context, path string) ([]byte, error)

	mu     sync.Mutex
	away   error // why the cluster does not answer; nil while it does
	seen   time.Time
	bound  map[string]bool // namespaces whose rights are there
	drift  map[string]string
	user   string
	failed map[string]string // namespaces that could not be brought in order
}

func (c Config) cluster(env clusterEnv) (*cluster, error) {
	conn, err := c.connection()
	if err != nil {
		return nil, err
	}
	// An API that takes a request and never answers it must not hold up a deployment for ever.
	short := rest.CopyConfig(conn.rest)
	short.Timeout = c.requestTimeout()
	cs, err := kubernetes.NewForConfig(short)
	if err != nil {
		return nil, errors.New(conn.clean(err.Error()))
	}
	dyn, err := dynamic.NewForConfig(short)
	if err != nil {
		return nil, errors.New(conn.clean(err.Error()))
	}
	k := newCluster(c, conn, cs, dyn, env)
	if k.long, err = kubernetes.NewForConfig(conn.rest); err != nil {
		return nil, errors.New(conn.clean(err.Error()))
	}
	k.exec = k.remote
	k.raw = func(ctx context.Context, path string) ([]byte, error) {
		return cs.CoreV1().RESTClient().Get().AbsPath(path).DoRaw(ctx)
	}
	return k, nil
}

type clusterEnv struct {
	id  string
	log *slog.Logger
}

func newCluster(c Config, conn *connection, cs kubernetes.Interface, dyn dynamic.Interface, env clusterEnv) *cluster {
	return &cluster{cfg: c, conn: conn, cs: cs, dyn: dyn, long: cs, id: labelValue(env.id), log: env.log,
		bound: map[string]bool{}, drift: map[string]string{}, failed: map[string]string{}}
}

func (c Config) requestTimeout() time.Duration {
	return time.Duration(max(1, c.RequestSeconds)) * time.Second
}

var notLabel = regexp.MustCompile(`[^a-z0-9.-]+`)

// labelValue makes an id fit a label or a name; one that had to be changed keeps its hash.
func labelValue(id string) string { return named(id, 63) }

func named(id string, limit int) string {
	s := strings.ToLower(strings.ReplaceAll(id, "_", "-"))
	s = strings.Trim(notLabel.ReplaceAllString(s, "-"), "-.")
	if len(s) <= limit && strings.ReplaceAll(id, "_", "-") == s && s != "" {
		return s
	}
	sum := sha256.Sum256([]byte(id))
	h := hex.EncodeToString(sum[:])[:10]
	if len(s) > limit-11 {
		s = strings.TrimRight(s[:limit-11], "-.")
	}
	return strings.TrimLeft(s+"-"+h, "-")
}

func (k *cluster) labels() map[string]string {
	return map[string]string{labelManaged: managed, labelInstance: k.id}
}

func ours(o metav1.Object) bool { return o.GetLabels()[labelManaged] == managed }

func (k *cluster) mine(o metav1.Object) bool { return ours(o) && o.GetLabels()[labelInstance] == k.id }

func selector(l map[string]string) string {
	var out []string
	for _, key := range keys(l) {
		out = append(out, key+"="+l[key])
	}
	return strings.Join(out, ",")
}

// envOf is the environment a spec's labels name, as a label value.
func envOf(labels map[string]string) string {
	if e := labels[coreEnvironment]; e != "" {
		return strings.ReplaceAll(named(e, 63), ".", "-")
	}
	return noEnvironment
}

func (c Config) namespace(env string) string { return named(c.NamespacePrefix+env, 63) }

// level is the pod security standard of Kild's namespaces. The volumes
// component does not have the setting: strict, until c/kubernetes says otherwise.
func (c Config) level() string {
	if c.PodSecurity == "" {
		return rootless
	}
	return c.PodSecurity
}

func quoted(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// ---- errors ----

// fail turns an API error into one that says what to do. No kubeconfig is ever in it.
func (k *cluster) fail(what string, err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	msg := k.conn.clean(err.Error())
	switch {
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case apierrors.IsUnauthorized(err):
		return connect.NewError(connect.CodeUnauthenticated, errors.New(k.refused()))
	case apierrors.IsForbidden(err) && isRBAC(msg):
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s: Kild may not do this in the cluster (%s). Press Test connection on the Kubernetes component: it lists the missing rights and has the role to apply", what, msg))
	case apierrors.IsForbidden(err), apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s: the cluster refused it: %s", what, msg))
	case apierrors.IsNotFound(err):
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("%s: %s", what, msg))
	case apierrors.IsConflict(err), apierrors.IsAlreadyExists(err):
		return connect.NewError(connect.CodeAborted, fmt.Errorf("%s: %s", what, msg))
	}
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s: the cluster does not answer (%s). Nothing was changed; Kild tries again", what, msg))
}

// isRBAC tells a missing right from an admission rule: both answer 403.
func isRBAC(msg string) bool {
	return strings.Contains(msg, "cannot ") && strings.Contains(msg, " resource ")
}

func (k *cluster) refused() string {
	at := ""
	if e := k.conn.expires; !e.IsZero() && time.Now().After(e) {
		at = " They ended on " + e.UTC().Format("2 January 2006 15:04 UTC") + "."
	}
	return "the cluster no longer accepts Kild's credentials." + at + " Services keep running. Paste a new kubeconfig in Settings → Components; for a token that ends in a year: kubectl create token kild -n kild-system --duration=8760h"
}

// ---- the API's health ----

// reach asks the cheapest question there is; it needs no rights but does check the credentials.
func (k *cluster) reach(ctx context.Context) (*version.Info, error) {
	ctx, cancel := context.WithTimeout(ctx, k.cfg.requestTimeout())
	defer cancel()
	v, err := k.cs.Discovery().ServerVersionWithContext(ctx)
	if err == nil {
		return v, nil
	}
	if apierrors.IsUnauthorized(err) {
		return nil, errors.New(k.refused())
	}
	why := k.conn.clean(err.Error())
	if done(ctx) { // which only says "context deadline exceeded"
		why = "nothing came back in time, as when a firewall drops what is sent"
	}
	return nil, fmt.Errorf("the cluster at %s does not answer: %s. Services there keep running, and nothing is restarted or removed until it does. Check from this server: curl -k %s",
		k.conn.rest.Host, why, quoted(k.conn.rest.Host+"/version"))
}

// ping reaches the cluster, keeps whether it is there, and says when that changes.
func (k *cluster) ping(ctx context.Context) (*version.Info, error) {
	v, err := k.reach(ctx)
	if err != nil && done(ctx) {
		return nil, err // whoever asked went away, not the cluster
	}
	k.mu.Lock()
	was := k.away
	k.away = err
	if err == nil {
		k.seen = time.Now()
	}
	k.mu.Unlock()
	switch {
	case err != nil && was == nil:
		k.log.Warn(err.Error())
	case err == nil && was != nil:
		k.log.Info("the cluster answers again")
	}
	return v, err
}

func (k *cluster) lost() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.away != nil {
		return connect.NewError(connect.CodeUnavailable, k.away)
	}
	return nil
}

// ---- who Kild is, and what it may do ----

func (k *cluster) whoami(ctx context.Context) (string, error) {
	k.mu.Lock()
	u := k.user
	k.mu.Unlock()
	if u != "" {
		return u, nil
	}
	r, err := k.cs.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authnv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	k.mu.Lock()
	k.user = r.Status.UserInfo.Username
	k.mu.Unlock()
	return r.Status.UserInfo.Username, nil
}

func (k *cluster) may(ctx context.Context, ns, verb, group, resource, name string) (bool, error) {
	resource, sub, _ := strings.Cut(resource, "/")
	r, err := k.cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authzv1.SelfSubjectAccessReview{Spec: authzv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: &authzv1.ResourceAttributes{Namespace: ns, Verb: verb, Group: group, Resource: resource, Subresource: sub, Name: name}}}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	return r.Status.Allowed, nil
}

// ---- namespaces ----

// space makes sure the environment's namespace is there, is Kild's, and that
// Kild may work in it. create false: an absent one is NotFound.
func (k *cluster) space(ctx context.Context, env string, create bool) (string, error) {
	name := k.cfg.namespace(env)
	for range 2 {
		ns, err := k.cs.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err) && create:
			k.unbind(name)
			_, err = k.cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name,
				Labels: map[string]string{labelManaged: managed, labelEnvironment: env, labelSecurity: k.cfg.level()}}}, metav1.CreateOptions{FieldManager: k.cfg.FieldManager})
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			if err != nil {
				return "", k.fail("make the namespace "+name, err)
			}
		case err != nil:
			return "", k.fail("look at the namespace "+name, err)
		case !ours(ns) || ns.Labels[labelEnvironment] != env:
			return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the cluster has a namespace %s already, and Kild did not make it, so Kild touches nothing in it. "+
				"Set another Namespace prefix for the Kubernetes component and its volumes; or, when nothing in it is needed: kubectl delete namespace %s", name, name))
		case ns.DeletionTimestamp != nil:
			k.unbind(name)
			return "", connect.NewError(connect.CodeUnavailable, fmt.Errorf("the namespace %s is just being removed. Deploy again in a minute; if it stays: kubectl describe namespace %s", name, name))
		case ns.Annotations[annEmpty] != "" && create:
			if err := k.markEmpty(ctx, name, nil); err != nil {
				return "", err
			}
		}
		return name, k.bind(ctx, name)
	}
	return "", connect.NewError(connect.CodeUnavailable, fmt.Errorf("the namespace %s comes and goes: something else removes it. Look with: kubectl get events -n %s", name, name))
}

// markEmpty notes since when a namespace has nothing in it; nil takes the note
// off, which every use of the namespace does first, so that it is not removed under it.
func (k *cluster) markEmpty(ctx context.Context, ns string, since any) error {
	b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{annEmpty: since}}})
	_, err := k.cs.CoreV1().Namespaces().Patch(ctx, ns, types.MergePatchType, b, metav1.PatchOptions{FieldManager: k.cfg.FieldManager})
	return k.fail("note that the namespace "+ns+" is empty", err)
}

func (k *cluster) unbind(ns string) {
	k.mu.Lock()
	delete(k.bound, ns)
	k.mu.Unlock()
}

// bind gives Kild its rights in one namespace. An identity that has them
// everywhere (a cluster admin) needs no binding. The binding is named after the
// identity, because the volumes component may have another one.
func (k *cluster) bind(ctx context.Context, ns string) error {
	k.mu.Lock()
	ok := k.bound[ns]
	k.mu.Unlock()
	if ok {
		return nil
	}
	probe := func() (bool, error) { return k.may(ctx, ns, "create", "batch", "jobs", "") }
	ok, err := probe()
	if err != nil {
		return k.fail("ask the cluster for Kild's rights", err)
	}
	if !ok {
		user, err := k.whoami(ctx)
		if err != nil {
			return k.fail("ask the cluster who Kild is", err)
		}
		if _, err = k.cs.RbacV1().RoleBindings(ns).Apply(ctx, applyrbac.RoleBinding(bindingName(user), ns).WithLabels(map[string]string{labelManaged: managed}).
			WithRoleRef(applyrbac.RoleRef().WithAPIGroup(rbacv1.GroupName).WithKind("ClusterRole").WithName(roleInside)).
			WithSubjects(subject(user)), metav1.ApplyOptions{FieldManager: k.cfg.FieldManager, Force: true}); err != nil {
			return k.fail("take the rights in the namespace "+ns, err)
		}
		// The API servers learn of a binding through a watch, so the first questions after it may still say no.
		for range 20 {
			if ok, err = probe(); ok || err != nil || done(ctx) {
				break
			}
			sleep(ctx, 250*time.Millisecond)
		}
		if !ok {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("Kild has no rights in the namespace %s even after binding the role %s to itself: the role is missing or older than this version. Press Test connection on the Kubernetes component and apply the role it shows", ns, roleInside))
		}
	}
	k.mu.Lock()
	k.bound[ns] = true
	k.mu.Unlock()
	return nil
}

func bindingName(user string) string {
	sum := sha256.Sum256([]byte(user))
	return "kild-" + hex.EncodeToString(sum[:])[:10]
}

func subject(user string) *applyrbac.SubjectApplyConfiguration {
	if ns, name, ok := serviceAccount(user); ok {
		return applyrbac.Subject().WithKind("ServiceAccount").WithNamespace(ns).WithName(name)
	}
	return applyrbac.Subject().WithAPIGroup(rbacv1.GroupName).WithKind("User").WithName(user)
}

func serviceAccount(user string) (ns, name string, ok bool) {
	rest, ok := strings.CutPrefix(user, "system:serviceaccount:")
	if !ok {
		return "", "", false
	}
	return strings.Cut(rest, ":")
}

// spaces are the namespaces with Kild's label, whichever Kild's.
func (k *cluster) spaces(ctx context.Context, extra map[string]string) ([]corev1.Namespace, error) {
	l := map[string]string{labelManaged: managed}
	maps.Copy(l, extra)
	list, err := k.cs.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: selector(l)})
	if err != nil {
		return nil, k.fail("list the namespaces", err)
	}
	return list.Items, nil
}

// ---- drift ----

// put applies a shared object, unless somebody took out a field that Kild had
// set. That is no conflict: the field has no owner any more, and the apply would
// bring it back without a word. So the object has a hash of what Kild applied,
// and while that is the same, whatever is missing was removed by somebody.
func put[C, O any](ctx context.Context, k *cluster, what, name string, client interface {
	Get(ctx context.Context, name string, opts metav1.GetOptions) (O, error)
	Apply(ctx context.Context, want C, opts metav1.ApplyOptions) (O, error)
}, want C) error {
	force := k.cfg.OnDrift == overwrite
	if !force {
		have, err := client.Get(ctx, name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return k.fail("look at "+what, err)
		}
		w, h := fieldsOf(want), fieldsOf(have)
		if err == nil && madeAs(w) == madeAs(h) {
			if gone := lostFields(w[specKey], h[specKey], "."+specKey); len(gone) > 0 {
				k.differs(what, "removed: "+strings.Join(gone, ", "))
				return nil
			}
		}
	}
	_, err := client.Apply(ctx, want, metav1.ApplyOptions{FieldManager: k.cfg.FieldManager, Force: force})
	return k.shared(what, err)
}

// made is the annotation with the hash of what Kild applies.
func made(want any) map[string]string {
	b, _ := json.Marshal(want)
	sum := sha256.Sum256(b)
	return map[string]string{annHash: hex.EncodeToString(sum[:])[:16]}
}

func madeAs(o map[string]any) string {
	s, _, _ := unstructured.NestedString(o, "metadata", "annotations", annHash)
	return s
}

func fieldsOf(o any) (m map[string]any) {
	b, _ := json.Marshal(o)
	_ = json.Unmarshal(b, &m)
	return m
}

// lostFields lists the fields of want that have does not have. A list counts as one value.
func lostFields(want, have any, at string) (out []string) {
	w, ok := want.(map[string]any)
	if !ok {
		if have == nil {
			return []string{at}
		}
		return nil
	}
	h, _ := have.(map[string]any)
	for _, f := range keys(w) {
		out = append(out, lostFields(w[f], h[f], at+"."+f)...)
	}
	return out
}

// shared notes the outcome of applying one shared object. A conflict means
// somebody else set one of Kild's fields: it stays theirs and is told.
func (k *cluster) shared(what string, err error) error {
	msg := ""
	if apierrors.IsConflict(err) {
		msg = conflict(k.conn.clean(err.Error()))
	} else if err != nil {
		return k.fail("set up "+what, err)
	}
	k.differs(what, msg)
	return nil
}

// differs notes how a shared object is not as Kild set it, "" when it is.
func (k *cluster) differs(what, msg string) {
	k.mu.Lock()
	was := k.drift[what]
	if msg == "" {
		delete(k.drift, what)
	} else {
		k.drift[what] = msg
	}
	k.mu.Unlock()
	switch msg {
	case was:
	case "":
		k.log.Info(what + " is as Kild set it again")
	default:
		k.log.Warn(what + " was changed outside Kild (" + msg + "). Kild leaves it. To put Kild's values back, set \"Changes by others\" to overwrite")
	}
}

var conflictPart = regexp.MustCompile(`conflict(?:s)? with "([^"]+)"[^:]*: ?([^\n]*)`)

// conflict shortens "Apply failed with 1 conflict: conflict with "kubectl-edit" using v1: .spec.ports" to who and what.
func conflict(msg string) string {
	var out []string
	for _, m := range conflictPart.FindAllStringSubmatch(msg, -1) {
		s := "by " + m[1]
		if f := strings.TrimSpace(m[2]); f != "" {
			s += ": " + f
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return clip(msg, 300)
	}
	slices.Sort(out)
	return strings.Join(slices.Compact(out), ", ")
}

// itself reports a conflict of Kild with Kild alone: what a create or a patch set, an apply may change.
func (k *cluster) itself(err error) bool {
	m := conflictPart.FindAllStringSubmatch(fmt.Sprint(err), -1)
	return apierrors.IsConflict(err) && len(m) > 0 && !slices.ContainsFunc(m, func(m []string) bool { return m[1] != k.cfg.FieldManager })
}

func (k *cluster) drifted() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []string
	for _, what := range keys(k.drift) {
		out = append(out, what+" ("+k.drift[what]+")")
	}
	return out
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
