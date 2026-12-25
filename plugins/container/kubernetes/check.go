package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

// oldest is the first minor version of Kubernetes 1 with stable pod failure
// policies, on which moving a workload rests.
const oldest = 31

// report collects the lines of Test connection.
type report struct {
	steps []*componentv1.TestStep
	at    time.Time
}

func (r *report) add(id, name, state, msg, fix, command string) {
	r.steps = append(r.steps, &componentv1.TestStep{Id: id, Name: name, State: state, Ok: state != "error", Message: msg, Fix: fix, Command: command, DurationMs: time.Since(r.at).Milliseconds()})
	r.at = time.Now()
}

func (r *report) answer(good string) *componentv1.TestConfigResponse {
	out := &componentv1.TestConfigResponse{Ok: true, Message: good, Steps: r.steps}
	for _, s := range r.steps {
		if s.State == "error" {
			out.Ok, out.Message = false, s.Message
			break
		}
	}
	return out
}

// early ends before the caller does: a cluster that hangs is then told by the
// step it hung at, not by a call that ran out of time.
func early(ctx context.Context) (context.Context, context.CancelFunc) {
	if end, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, end.Add(-time.Until(end)/5))
	}
	return context.WithCancel(ctx)
}

// basics are the checks both components need. ok false: nothing more can be asked.
func (r *report) basics(ctx context.Context, raw json.RawMessage, open func(Config) (*cluster, error)) (*cluster, *version.Info, bool) {
	r.at = time.Now()
	c, err := decode(raw)
	if err != nil {
		r.add("kubeconfig", "Kubeconfig", "error", err.Error(), "", "")
		return nil, nil, false
	}
	k, err := open(c)
	if err != nil {
		command := "kubectl config view --raw --minify --flatten"
		if !strings.Contains(err.Error(), command) { // it would print the same again, as for EKS
			command = ""
		}
		r.add("kubeconfig", "Kubeconfig", "error", err.Error(), "", command)
		return nil, nil, false
	}
	switch e := k.conn.expires; {
	case e.IsZero():
		r.add("kubeconfig", "Kubeconfig", "ok", "Uses "+k.conn.from, "", "")
	case time.Until(e) < time.Duration(c.ExpiryWarnDays)*24*time.Hour:
		state := "warn"
		if time.Now().After(e) {
			state = "error"
		}
		r.add("kubeconfig", "Kubeconfig", state, "Its credentials end on "+e.UTC().Format("2 January 2006")+". Services go on, but Kild cannot reach the cluster after that", "Paste a kubeconfig with a new token", "kubectl create token kild -n kild-system --duration=8760h")
	default:
		r.add("kubeconfig", "Kubeconfig", "ok", "Uses "+k.conn.from+", whose credentials end on "+e.UTC().Format("2 January 2006"), "", "")
	}
	v, err := k.reach(ctx)
	if err != nil {
		r.add("cluster", "Cluster", "error", err.Error(), "", "curl -k "+quoted(k.conn.rest.Host+"/version"))
		return nil, nil, false
	}
	if n, err := strconv.Atoi(strings.TrimRight(v.Minor, "+")); err == nil && v.Major == "1" && n < oldest {
		r.add("cluster", "Cluster", "warn", fmt.Sprintf("Kubernetes %s. Kild needs 1.%d or newer to move a service off a node by itself", v.GitVersion, oldest), "Upgrade the cluster", "")
	} else {
		r.add("cluster", "Cluster", "ok", "Kubernetes "+v.GitVersion, "", "")
	}
	user, err := k.whoami(ctx)
	if err != nil {
		r.add("rights", "Rights", "error", k.fail("ask who Kild is", err).Error(), "", "")
		return nil, nil, false
	}
	missing, err := k.missingRights(ctx)
	apply := "kubectl apply -f - <<'KILD'\n" + c.roleManifest(user) + "KILD"
	switch {
	case err != nil:
		r.add("rights", "Rights", "error", k.fail("ask for Kild's rights", err).Error(), "", "")
		return nil, nil, false
	case len(missing) > 0:
		more := ""
		if n := len(missing); n > 8 {
			missing, more = missing[:8], fmt.Sprintf(" and %d more", n-8)
		}
		r.add("rights", "Rights", "error", user+" may not: "+strings.Join(missing, "; ")+more, "Apply Kild's role as an administrator of the cluster, then test again. It gives rights only inside the namespaces Kild makes", apply)
		return k, v, false
	}
	if admin, err := k.may(ctx, "kube-system", "create", "", "secrets", ""); err == nil && admin {
		r.add("rights", "Rights", "warn", user+" is an administrator of the whole cluster. Kild needs much less", "Make a service account for Kild that has only its role: the guide \"Kubernetes\" has the commands", apply)
	} else {
		r.add("rights", "Rights", "ok", user+" has what Kild needs", "", "")
	}
	return k, v, true
}

func (b *backend) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	ctx, cancel := early(ctx)
	defer cancel()
	r := &report{}
	k, v, ok := r.basics(ctx, raw, b.open)
	if !ok {
		b.standing(ctx, r, nil) // what waits for the cluster is worth knowing just now
		return r.answer("")
	}
	c := k.cfg
	l := newLive(k, nil)
	defer l.cancel()
	n := l.nodes(ctx)
	switch {
	case !n.known:
		r.add("nodes", "Nodes", "error", "The cluster did not list its nodes in time", "Test again. If it stays, the cluster's API is overloaded or the way to it is slow", "kubectl get nodes")
	case n.ready == 0:
		r.add("nodes", "Nodes", "error", "No node of the cluster can take a service", "Look why they are not ready", "kubectl get nodes")
	default:
		r.add("nodes", "Nodes", "ok", fmt.Sprintf("%s ready: %s, %d cores and %d GiB for services", about(n.ready, "node", "nodes"), strings.Join(n.archs, " and "), n.cpu, n.memory>>30), "", "")
	}
	if classes, err := k.cs.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{}); err != nil {
		r.add("storage", "Volumes", "error", k.fail("list the storage classes", err).Error(), "", "")
	} else if len(classes.Items) == 0 {
		r.add("storage", "Volumes", "warn", "The cluster has no storage class, so services there can have no volumes", "Install one, for example: https://github.com/rancher/local-path-provisioner", "")
	} else {
		var list []string
		for i := range classes.Items {
			s := classes.Items[i].Name
			if isDefault(&classes.Items[i]) {
				s += " (default)"
			}
			list = append(list, s)
		}
		r.add("storage", "Volumes", "ok", "Storage classes: "+strings.Join(list, ", ")+". Add the component Kubernetes volumes (v/csi) to use one", "", "")
	}
	if c.NetworkPolicy {
		if how := k.enforcer(v, l.provider(ctx)); how != "" {
			r.add("network", "Separate environments", "ok", how+" keeps services of other namespaces out", "", "")
		} else {
			r.add("network", "Separate environments", "warn", "Kild sets a network policy for every environment, but cannot tell that this cluster's network plugin enforces them. If it does not, every pod of the cluster can reach your services and databases",
				"Use a network plugin that enforces policies (Calico, Cilium and Antrea do; Flannel alone does not). To see yours:", "kubectl get pods -n kube-system -o wide")
		}
	} else {
		r.add("network", "Separate environments", "warn", "Off: every pod of the cluster can reach your services and databases", "Turn Keep environments apart on", "")
	}
	switch _, _, err := c.logins(); {
	case err != nil:
		r.add("registry", "Images Kild builds", "error", err.Error(), "", "")
	case c.RegistryAddress == "":
		r.add("registry", "Images Kild builds", "warn", "The nodes cannot reach Kild's own registry, which listens on this server only. Images from public registries work; services built from a repository do not",
			"Give Kild's registry an address, and set it as Address of Kild's registry", "")
	default:
		r.add("registry", "Images Kild builds", "ok", "The nodes pull them from "+c.RegistryAddress, "", "")
	}
	if _, err := k.raw(ctx, "/apis/metrics.k8s.io/v1beta1"); err != nil {
		r.add("metrics", "CPU and memory", "ok", "The cluster has no metrics server, so Kild measures inside the containers (this needs a shell in the image)", "", "")
	} else {
		r.add("metrics", "CPU and memory", "ok", "From the cluster's metrics server", "", "")
	}
	b.standing(ctx, r, k)
	return r.answer(fmt.Sprintf("Kubernetes %s with %s", v.GitVersion, about(n.total, "node", "nodes")))
}

// standing adds what is wrong with what runs there now: drift, namespaces of others, and what waits to be removed.
func (b *backend) standing(ctx context.Context, r *report, k *cluster) {
	if k == nil { // it does not answer
	} else if list, err := k.cs.CoreV1().Namespaces().List(ctx, metav1.ListOptions{}); err == nil {
		var foreign []string
		for i := range list.Items {
			if n := &list.Items[i]; strings.HasPrefix(n.Name, k.cfg.NamespacePrefix+"env-") && !ours(n) {
				foreign = append(foreign, n.Name)
			}
		}
		if len(foreign) > 0 {
			r.add("namespaces", "Namespaces", "warn", "Not Kild's, though they are named like it: "+strings.Join(foreign, ", ")+". Kild touches nothing in them", "Set another Namespace prefix if an environment needs one of these names", "")
		}
	}
	l, err := b.live()
	if err != nil {
		return
	}
	if d := l.drifted(); len(d) > 0 {
		r.add("drift", "Changes outside Kild", "warn", strings.Join(d, "; "), "Kild leaves them. To put its own values back, set \"Changes by others\" to overwrite", "")
	}
	l.cluster.mu.Lock()
	var bad []string
	for _, ns := range keys(l.failed) {
		bad = append(bad, ns+": "+l.failed[ns])
	}
	l.cluster.mu.Unlock()
	if len(bad) > 0 {
		r.add("failed", "Namespaces out of order", "warn", strings.Join(bad, "; "), "", "")
	}
	l.mu.Lock()
	waiting := keys(l.pending)
	l.mu.Unlock()
	if len(waiting) > 0 {
		r.add("pending", "Waiting to be removed", "warn", strings.Join(waiting, ", ")+". The cluster did not answer when they were deleted; Kild removes them once it does", "", "")
	}
}

// provider is the first node's provider, which names kind clusters.
func (l *live) provider(ctx context.Context) string {
	list, err := l.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil || len(list.Items) == 0 {
		return ""
	}
	return list.Items[0].Spec.ProviderID
}

// enforcer names what enforces network policies, "" when nothing says so. No
// API tells it; the plugins that do are known by the API groups they add.
// (Flannel accepts policies and does nothing with them; so does EKS until its
// policy agent is turned on, whose groups are there either way.)
func (k *cluster) enforcer(v *version.Info, provider string) string {
	switch {
	case strings.Contains(v.GitVersion, "+k3s"):
		return "k3s"
	case strings.Contains(v.GitVersion, "+rke2"):
		return "RKE2"
	case strings.HasPrefix(provider, "kind://"):
		return "kind"
	}
	groups, err := k.cs.Discovery().ServerGroups()
	if err != nil {
		return ""
	}
	for _, g := range groups.Groups {
		switch g.Name {
		case "crd.projectcalico.org", "projectcalico.org", "operator.tigera.io":
			return "Calico"
		case "cilium.io":
			return "Cilium"
		case "crd.antrea.io", "controlplane.antrea.io":
			return "Antrea"
		}
	}
	return ""
}

func isDefault(c *storagev1.StorageClass) bool {
	return c.Annotations["storageclass.kubernetes.io/is-default-class"] == "true"
}

// ---- v/csi ----

var (
	snapshotGVR      = schema.GroupVersionResource{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"}
	snapshotClassGVR = schema.GroupVersionResource{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshotclasses"}
)

func (d *driver) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	ctx, cancel := early(ctx)
	defer cancel()
	r := &report{}
	k, v, ok := r.basics(ctx, raw, d.connect)
	if !ok {
		return r.answer("")
	}
	class, err := k.class(ctx, "")
	if err != nil {
		r.add("class", "Storage class", "error", err.Error(), "", "kubectl get storageclass")
		return r.answer("")
	}
	msg, state, fix := class.Name+" ("+class.Provisioner+")", "ok", ""
	if class.AllowVolumeExpansion == nil || !*class.AllowVolumeExpansion {
		state, msg, fix = "warn", msg+" does not let volumes grow", "Choose the size with room to spare, or, if the driver can do it: kubectl patch storageclass "+class.Name+` -p '{"allowVolumeExpansion":true}'`
	}
	if class.ReclaimPolicy != nil && *class.ReclaimPolicy == "Retain" {
		state, msg = "warn", msg+". It keeps the data of deleted volumes (reclaimPolicy Retain), which you remove yourself: kubectl get pv"
	}
	r.add("class", "Storage class", state, msg, fix, "")
	switch name := k.cfg.SnapshotClass; {
	case name == "":
		r.add("snapshots", "Snapshots", "ok", "Off. Set a snapshot class to have them, when the cluster has one", "", "kubectl get volumesnapshotclass")
	default:
		sc, err := k.dyn.Resource(snapshotClassGVR).Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			r.add("snapshots", "Snapshots", "error", "The cluster has no snapshot class "+name, "Clear Snapshot class, or set one of these", "kubectl get volumesnapshotclass")
		case err != nil:
			r.add("snapshots", "Snapshots", "error", k.fail("look for the snapshot class", err).Error(), "", "")
		case fmt.Sprint(sc.Object["driver"]) != class.Provisioner:
			r.add("snapshots", "Snapshots", "error", fmt.Sprintf("%s is for volumes of %v, and %s makes volumes of %s", name, sc.Object["driver"], class.Name, class.Provisioner), "Choose two classes of the same driver", "")
		default:
			r.add("snapshots", "Snapshots", "ok", "With "+name, "", "")
		}
	}
	return r.answer("Kubernetes " + v.GitVersion + ", volumes from " + class.Name)
}

// class is the storage class of new volumes, or the named one.
func (k *cluster) class(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	if name == "" {
		name = k.cfg.StorageClass
	}
	if name != "" {
		c, err := k.cs.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the cluster has no storage class %s. Set another one in Settings → Components → Kubernetes volumes", name))
		}
		return c, k.fail("look for the storage class "+name, err)
	}
	list, err := k.cs.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, k.fail("list the storage classes", err)
	}
	for i := range list.Items {
		if isDefault(&list.Items[i]) {
			return &list.Items[i], nil
		}
	}
	if len(list.Items) == 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the cluster has no storage class, so it cannot make volumes. Install one, for example https://github.com/rancher/local-path-provisioner"))
	}
	return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the cluster has no default storage class. Set one in Settings → Components → Kubernetes volumes"))
}

func (d *driver) options(ctx context.Context, req *componentv1.ResolveOptionsRequest) ([]*componentv1.Option, error) {
	c, err := decode(req.Config)
	if err != nil {
		return nil, err
	}
	k, err := d.connect(c)
	if err != nil {
		return nil, err
	}
	if _, err := k.ping(ctx); err != nil {
		return nil, err
	}
	var out []*componentv1.Option
	if req.Rpc == "snapshotClass" {
		list, err := k.dyn.Resource(snapshotClassGVR).List(ctx, metav1.ListOptions{})
		if apierrors.IsNotFound(err) {
			return nil, nil // the cluster has no snapshots at all
		}
		if err != nil {
			return nil, k.fail("list the snapshot classes", err)
		}
		for _, x := range list.Items {
			out = append(out, &componentv1.Option{Value: x.GetName(), Label: x.GetName(), Description: fmt.Sprint(x.Object["driver"])})
		}
		return out, nil
	}
	list, err := k.cs.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, k.fail("list the storage classes", err)
	}
	for i := range list.Items {
		x := &list.Items[i]
		label := x.Name
		if isDefault(x) {
			label += " (default)"
		}
		out = append(out, &componentv1.Option{Value: x.Name, Label: label, Description: x.Provisioner})
	}
	return out, nil
}
