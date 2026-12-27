package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// v/csi: a volume is a claim. What a volume is to the core (its id, size,
// lease and generation) is an annotation of the claim itself, written against
// the version it was read at, so two writers cannot both win and nothing about
// a volume is anywhere else.

const (
	claimKind   = "claim"
	annVolume   = "kild.dev/volume"
	annSnapshot = "kild.dev/snapshot"
	annUsed     = "kild.dev/used-bytes"
	labelSnap   = "kild.dev/snapshot"
	minClaim    = 1 << 20
	maxClaim    = 1 << 56
)

type driver struct {
	volumev1connect.UnimplementedVolumeServiceHandler
	env  *sdk.Env
	open func(Config) (*cluster, error)

	mu    sync.Mutex
	k     *cluster
	stop  context.CancelFunc
	where map[string]string // volume id → namespace
	used  map[string]usage
}

type usage struct {
	at          time.Time
	used, files uint64
	free        uint64
}

type snapshot struct {
	ID        string            `json:"id"`
	Volume    string            `json:"volume"`
	CreatedMs int64             `json:"createdMs"`
	Bytes     uint64            `json:"bytes"`
	Labels    map[string]string `json:"labels,omitempty"`
	Deleted   bool              `json:"deleted,omitempty"` // a volume made from it still waits for it
}

func claimName(volume string) string { return named("vol-"+volume, 63) }

func readMeta(c *corev1.PersistentVolumeClaim) (*dir.Meta, error) {
	m := &dir.Meta{}
	if err := json.Unmarshal([]byte(c.Annotations[annVolume]), m); err != nil || m.VolumeID == "" {
		return nil, connect.NewError(connect.CodeDataLoss, fmt.Errorf("the claim %s/%s lost the annotation %s, in which Kild keeps what the volume is. Its data is untouched", c.Namespace, c.Name, annVolume))
	}
	return m, nil
}

func (d *driver) connect(c Config) (*cluster, error) {
	if d.open != nil {
		return d.open(c)
	}
	return c.cluster(clusterEnv{d.env.InstanceID, d.env.Logger})
}

func (d *driver) configure(_ context.Context, raw json.RawMessage) error {
	c, err := decode(raw)
	if err != nil {
		return err
	}
	k, err := d.connect(c)
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	d.mu.Lock()
	if d.stop != nil {
		d.stop()
	}
	d.k, d.stop, d.where = k, stop, map[string]string{}
	d.mu.Unlock()
	go func() {
		for !done(ctx) {
			_, _ = k.ping(ctx) // kept, and said, by ping
			sleep(ctx, time.Duration(max(1, c.CheckSeconds))*time.Second)
		}
	}()
	return nil
}

func (d *driver) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stop != nil {
		d.stop()
	}
}

func (d *driver) health(context.Context) error { // of this program, as in service.go
	_, err := d.cluster()
	return err
}

func (d *driver) cluster() (*cluster, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.k == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("v/csi is not configured yet"))
	}
	return d.k, nil
}

func (d *driver) GetCapabilities(context.Context, *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	k, err := d.cluster()
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: &volumev1.Capabilities{
		Kind: claimKind, Resize: true, Quota: true, Snapshots: err == nil && k.cfg.SnapshotClass != ""}}), nil
}

func check(s *volumev1.VolumeSpec) *componentv1.Diagnostics {
	out := &componentv1.Diagnostics{}
	bad := func(p, code, msg string) {
		out.Errors = append(out.Errors, &componentv1.FieldError{Path: p, Code: code, Message: msg})
	}
	if !dir.ValidID(s.GetVolumeId()) {
		bad("/volumeId", "pattern", strconv.Quote(s.GetVolumeId())+" is not a volume id")
	}
	if n := s.GetSizeBytes(); n != 0 && (n < minClaim || n > maxClaim) {
		bad("/sizeBytes", "range", "a volume is at least 1 MiB")
	}
	if s.GetGroupId() != "" {
		bad("/groupId", "unsupported", "volumes in a cluster have a size each: size groups need volumes on Kild's own machines")
	}
	return out
}

func (d *driver) Validate(_ context.Context, req *connect.Request[volumev1.ValidateRequest]) (*connect.Response[volumev1.ValidateResponse], error) {
	return connect.NewResponse(&volumev1.ValidateResponse{Diagnostics: check(req.Msg.Spec)}), nil
}

func asked(s *volumev1.VolumeSpec) error {
	if e := check(s).Errors; len(e) > 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New(e[0].Path+": "+e[0].Message))
	}
	return nil
}

// ---- finding claims ----

func missing(volume string) error {
	return connect.NewError(connect.CodeNotFound, fmt.Errorf("the cluster has no volume %s", volume))
}

// volumesHere is the label of a namespace that has volumes of this component.
func (k *cluster) volumesHere() string { return "volumes.kild.dev/" + k.id }

// withVolumes are the namespaces to look in. Another Kild's are not among them, so a refusal is never theirs.
func (k *cluster) withVolumes(ctx context.Context) ([]string, error) {
	list, err := k.spaces(ctx, map[string]string{k.volumesHere(): "true"})
	var out []string
	for i := range list {
		if list[i].DeletionTimestamp == nil { // else its volumes go with it
			out = append(out, list[i].Name)
		}
	}
	return out, err
}

// inside does something in a namespace, and takes Kild's rights in it once more when they are gone. What is
// refused after that is an error and not "no such volume": the core would make that one again, empty.
func (k *cluster) inside(ctx context.Context, ns string, do func() error) error {
	err := do()
	if apierrors.IsForbidden(err) {
		k.unbind(ns)
		if err := k.bind(ctx, ns); err != nil {
			return err
		}
		err = do()
	}
	return err
}

// all are this component's claims, namespace by namespace: Kild has no right to list the whole cluster's.
func (d *driver) all(ctx context.Context, k *cluster) ([]corev1.PersistentVolumeClaim, error) {
	spaces, err := k.withVolumes(ctx)
	if err != nil {
		return nil, err
	}
	var out []corev1.PersistentVolumeClaim
	for _, ns := range spaces {
		var list *corev1.PersistentVolumeClaimList
		if err := k.inside(ctx, ns, func() (err error) {
			list, err = k.cs.CoreV1().PersistentVolumeClaims(ns).List(ctx, metav1.ListOptions{LabelSelector: selector(k.labels())})
			return err
		}); err != nil {
			return nil, k.fail("list the volumes", err)
		}
		out = append(out, list.Items...)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	clear(d.where)
	for i := range out {
		if m, err := readMeta(&out[i]); err == nil {
			d.where[m.VolumeID] = out[i].Namespace
		}
	}
	return slices.DeleteFunc(out, func(c corev1.PersistentVolumeClaim) bool { return c.DeletionTimestamp != nil }), nil
}

func (d *driver) claim(ctx context.Context, k *cluster, volume string) (*corev1.PersistentVolumeClaim, *dir.Meta, error) {
	if !dir.ValidID(volume) {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is not a volume id", volume))
	}
	if err := k.lost(); err != nil {
		return nil, nil, err
	}
	d.mu.Lock()
	ns := d.where[volume]
	d.mu.Unlock()
	if ns == "" {
		if _, err := d.all(ctx, k); err != nil {
			return nil, nil, err
		}
		d.mu.Lock()
		ns = d.where[volume]
		d.mu.Unlock()
		if ns == "" {
			return nil, nil, missing(volume)
		}
	}
	var c *corev1.PersistentVolumeClaim
	err := k.inside(ctx, ns, func() (err error) {
		c, err = k.cs.CoreV1().PersistentVolumeClaims(ns).Get(ctx, claimName(volume), metav1.GetOptions{})
		return err
	})
	if apierrors.IsNotFound(err) || err == nil && (c.DeletionTimestamp != nil || !k.mine(c)) {
		return nil, nil, missing(volume)
	}
	if err != nil {
		return nil, nil, k.fail("look for the volume "+volume, err)
	}
	m, err := readMeta(c)
	return c, m, err
}

// change edits what a claim says about its volume; do returns whether to write it. Another writer in between starts it over.
func (d *driver) change(ctx context.Context, volume string, do func(c *corev1.PersistentVolumeClaim, m *dir.Meta) (bool, error)) (*dir.Meta, error) {
	k, err := d.cluster()
	if err != nil {
		return nil, err
	}
	var out *dir.Meta
	err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		c, m, err := d.claim(ctx, k, volume)
		if err != nil {
			return err
		}
		out = m
		write, derr := do(c, m)
		if write {
			b, err := json.Marshal(m)
			if err != nil {
				return err
			}
			c.Annotations[annVolume] = string(b)
			if _, err := k.cs.CoreV1().PersistentVolumeClaims(c.Namespace).Update(ctx, c, metav1.UpdateOptions{FieldManager: k.cfg.FieldManager}); err != nil {
				return err
			}
		}
		return derr
	})
	return out, k.fail("change the volume "+volume, err)
}

// ---- the volume's life ----

func (k *cluster) newClaim(ns string, m *dir.Meta, class *string, from *corev1.TypedLocalObjectReference) *corev1.PersistentVolumeClaim {
	b, _ := json.Marshal(m)
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: claimName(m.VolumeID), Labels: k.labels(), Annotations: map[string]string{annVolume: string(b)}},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, StorageClassName: class, DataSource: from,
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: quantity(int64(m.SizeBytes))}}}} //nolint:gosec // check caps it
}

func (d *driver) make(ctx context.Context, k *cluster, s *volumev1.VolumeSpec, size uint64, class *string, from *corev1.TypedLocalObjectReference, ns string) (*dir.Meta, error) {
	m := &dir.Meta{VolumeID: s.VolumeId, SizeBytes: size, CreatedMs: time.Now().UnixMilli(), Labels: s.Labels}
	b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]string{k.volumesHere(): "true"}}})
	if _, err := k.cs.CoreV1().Namespaces().Patch(ctx, ns, types.MergePatchType, b, metav1.PatchOptions{FieldManager: k.cfg.FieldManager}); err != nil {
		return nil, k.fail("make the volume", err)
	}
	_, err := k.cs.CoreV1().PersistentVolumeClaims(ns).Create(ctx, k.newClaim(ns, m, class, from), metav1.CreateOptions{FieldManager: k.cfg.FieldManager})
	if apierrors.IsAlreadyExists(err) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the namespace %s has a claim %s already that is not this volume's, or that is still being removed. Try again in a minute; to see it: kubectl -n %s describe pvc %s", ns, claimName(s.VolumeId), ns, claimName(s.VolumeId)))
	}
	if err != nil {
		return nil, k.fail("make the volume", err)
	}
	d.mu.Lock()
	d.where[s.VolumeId] = ns
	d.mu.Unlock()
	return m, nil
}

func (d *driver) Create(ctx context.Context, req *connect.Request[volumev1.CreateRequest]) (*connect.Response[volumev1.CreateResponse], error) {
	s := req.Msg.Spec
	if err := asked(s); err != nil {
		return nil, err
	}
	k, err := d.cluster()
	if err != nil {
		return nil, err
	}
	size := s.SizeBytes
	if size == 0 {
		size = uint64(max(1, k.cfg.DefaultGiB)) << 30 //nolint:gosec // the schema caps it
	}
	_, m, err := d.claim(ctx, k, s.VolumeId)
	switch {
	case err == nil && s.SizeBytes > m.SizeBytes: // the default is for new volumes only
		m, err = d.grow(ctx, s.VolumeId, size)
	case connect.CodeOf(err) == connect.CodeNotFound:
		class, cerr := k.class(ctx, "") // said here, not by a claim that waits for ever
		if cerr != nil {
			return nil, cerr
		}
		ns, serr := k.space(ctx, envOf(s.Labels), true)
		if serr != nil {
			return nil, serr
		}
		m, err = d.make(ctx, k, s, size, &class.Name, nil, ns)
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.CreateResponse{Volume: m.Proto(claimKind)}), nil
}

func (d *driver) Get(ctx context.Context, req *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	k, err := d.cluster()
	if err != nil {
		return nil, err
	}
	_, m, err := d.claim(ctx, k, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.GetResponse{Volume: m.Proto(claimKind)}), nil
}

func (d *driver) List(ctx context.Context, req *connect.Request[volumev1.ListRequest]) (*connect.Response[volumev1.ListResponse], error) {
	k, err := d.cluster()
	if err != nil {
		return nil, err
	}
	all, err := d.all(ctx, k)
	if err != nil {
		return nil, err
	}
	out := &volumev1.ListResponse{}
	for i := range all {
		if m, err := readMeta(&all[i]); err == nil && matches(m.Labels, req.Msg.Labels) {
			out.Volumes = append(out.Volumes, m.Proto(claimKind))
		}
	}
	return connect.NewResponse(out), nil
}

func (d *driver) Resize(ctx context.Context, req *connect.Request[volumev1.ResizeRequest]) (*connect.Response[volumev1.ResizeResponse], error) {
	m, err := d.grow(ctx, req.Msg.VolumeId, req.Msg.SizeBytes)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.ResizeResponse{Volume: m.Proto(claimKind)}), nil
}

// grow asks the storage for more. A claim that no pod ever used has no storage
// yet (most classes wait to see where the pod goes), and the cluster refuses to
// change such a claim: it is made again instead, with nothing to lose.
func (d *driver) grow(ctx context.Context, volume string, size uint64) (*dir.Meta, error) {
	k, err := d.cluster()
	if err != nil {
		return nil, err
	}
	var again *corev1.PersistentVolumeClaim
	m, err := d.change(ctx, volume, func(c *corev1.PersistentVolumeClaim, m *dir.Meta) (bool, error) {
		again = nil
		switch {
		case size < m.SizeBytes:
			return false, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("volumes only grow: %d bytes is smaller than the current %d. To shrink, create a smaller volume and copy the data", size, m.SizeBytes))
		case size > maxClaim:
			return false, connect.NewError(connect.CodeInvalidArgument, errors.New("no storage is that large"))
		case size == m.SizeBytes:
			return false, nil
		}
		m.SizeBytes = size
		if c.Status.Phase != corev1.ClaimBound && c.Spec.VolumeName == "" {
			again = c
			return false, nil
		}
		if c.Status.Phase == corev1.ClaimPending { // it is being bound just now, and refused until it is: change looks again
			return false, apierrors.NewConflict(corev1.Resource("persistentvolumeclaims"), c.Name, errors.New("its storage is being bound"))
		}
		class, err := k.class(ctx, ptr.Deref(c.Spec.StorageClassName, ""))
		if err != nil {
			return false, err
		}
		if !ptr.Deref(class.AllowVolumeExpansion, false) {
			return false, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the storage class %s does not let volumes grow. If its driver (%s) can: kubectl patch storageclass %s -p '{\"allowVolumeExpansion\":true}'. Otherwise make a larger volume and copy the data", class.Name, class.Provisioner, class.Name))
		}
		c.Spec.Resources.Requests[corev1.ResourceStorage] = quantity(int64(size)) //nolint:gosec // capped above
		return true, nil
	})
	if err != nil || again == nil {
		return m, err
	}
	// Between the two claims there is none, and what the volume was restored from is written only there. So
	// whoever asked may give up now, and this goes on; and when the larger one is refused, the old one comes back.
	safe := context.WithoutCancel(ctx)
	api := k.cs.CoreV1().PersistentVolumeClaims(again.Namespace)
	opt := only(again)
	opt.Preconditions.ResourceVersion = &again.ResourceVersion // bound meanwhile: refused, and looked at again
	err = api.Delete(safe, again.Name, opt)
	if apierrors.IsConflict(err) && !done(ctx) {
		sleep(ctx, 100*time.Millisecond)
		return d.grow(ctx, volume, size)
	}
	if err = k.fail("make the volume larger", err); err != nil && connect.CodeOf(err) != connect.CodeUnavailable { // without an answer it may be gone
		return nil, err
	}
	put := func(c *corev1.PersistentVolumeClaim) error { // gives the cluster's own words, because fail says that nothing was changed
		ctx, cancel := context.WithTimeout(safe, k.cfg.requestTimeout())
		defer cancel()
		for {
			_, err := api.Create(ctx, c, metav1.CreateOptions{FieldManager: k.cfg.FieldManager})
			if apierrors.IsAlreadyExists(err) { // the old one is still going, or this one is there and the answer got lost
				if x, gerr := api.Get(ctx, c.Name, metav1.GetOptions{}); gerr == nil && x.DeletionTimestamp == nil && x.Annotations[annVolume] == c.Annotations[annVolume] {
					return nil
				}
			}
			if code := connect.CodeOf(k.fail("", err)); err == nil || code != connect.CodeAborted && code != connect.CodeUnavailable || done(ctx) {
				return err
			}
			sleep(ctx, 200*time.Millisecond)
		}
	}
	if err = put(k.newClaim(again.Namespace, m, again.Spec.StorageClassName, again.Spec.DataSource)); err == nil {
		return m, nil
	}
	old := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: again.Namespace, Name: again.Name, Labels: again.Labels,
		Annotations: map[string]string{annVolume: again.Annotations[annVolume]}}, Spec: again.Spec}
	if back := put(old); back != nil {
		return nil, connect.NewError(connect.CodeDataLoss, fmt.Errorf("the volume %s has no claim in the cluster any more: %s, and it could not be put back either (%s). No service had written to it yet. If it was restored from a backup or a snapshot, restore that again; else deploy again, which makes it new", volume, k.conn.clean(err.Error()), k.conn.clean(back.Error())))
	}
	return nil, k.fail("make the volume larger", err)
}

func (d *driver) Delete(ctx context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	k, err := d.cluster()
	if err != nil {
		return nil, err
	}
	err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		c, m, err := d.claim(ctx, k, req.Msg.VolumeId)
		if err != nil {
			return err
		}
		if m.Lease != nil {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("volume %s is attached to workload %s. Stop it first", m.VolumeID, m.Lease.WorkloadID))
		}
		opt := only(c)
		opt.Preconditions.ResourceVersion = &c.ResourceVersion // attached meanwhile: looked at again
		err = k.cs.CoreV1().PersistentVolumeClaims(c.Namespace).Delete(ctx, c.Name, opt)
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
	if err != nil {
		return nil, k.fail("delete the volume", err)
	}
	d.mu.Lock()
	delete(d.where, req.Msg.VolumeId)
	delete(d.used, req.Msg.VolumeId)
	d.mu.Unlock()
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}

func (d *driver) Attach(ctx context.Context, req *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	m, err := d.change(ctx, req.Msg.VolumeId, func(_ *corev1.PersistentVolumeClaim, m *dir.Meta) (bool, error) { return m.Attach(req.Msg) })
	if err != nil {
		return nil, err
	}
	v := m.Proto(claimKind)
	return connect.NewResponse(&volumev1.AttachResponse{Lease: v.Lease, Volume: v}), nil
}

func (d *driver) Detach(ctx context.Context, req *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	if _, err := d.change(ctx, req.Msg.VolumeId, func(_ *corev1.PersistentVolumeClaim, m *dir.Meta) (bool, error) { return m.Detach(req.Msg) }); err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.DetachResponse{}), nil
}

// Usage asks inside the pod that has the volume; no API of the cluster says it.
// While nothing runs with it, the last answer stands.
func (d *driver) Usage(ctx context.Context, req *connect.Request[volumev1.UsageRequest]) (*connect.Response[volumev1.UsageResponse], error) {
	k, err := d.cluster()
	if err != nil {
		return nil, err
	}
	c, m, err := d.claim(ctx, k, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	u, ok := d.used[m.VolumeID]
	d.mu.Unlock()
	if !ok || time.Since(u.at) > time.Duration(max(1, k.cfg.UsageSeconds))*time.Second {
		now, err := k.measure(ctx, c)
		switch {
		case err == nil:
			u, ok = now, true
			if strconv.FormatUint(u.used, 10) != c.Annotations[annUsed] {
				c.Annotations[annUsed] = strconv.FormatUint(u.used, 10)
				_, _ = k.cs.CoreV1().PersistentVolumeClaims(c.Namespace).Update(ctx, c, metav1.UpdateOptions{FieldManager: k.cfg.FieldManager}) // the next one writes it
			}
		case !ok:
			u = usage{at: time.Now()}
			if u.used, _ = strconv.ParseUint(c.Annotations[annUsed], 10, 64); u.used == 0 && c.Status.Phase == corev1.ClaimBound {
				u.used = 4096 // not known, and not empty: something mounted it
			}
			u.free = m.SizeBytes - min(m.SizeBytes, u.used)
		}
		d.mu.Lock()
		d.used[m.VolumeID] = u
		d.mu.Unlock()
	}
	return connect.NewResponse(&volumev1.UsageResponse{UsedBytes: u.used, SizeBytes: m.SizeBytes, FreeBytes: u.free, Files: u.files, MeasuredAtMs: u.at.UnixMilli()}), nil
}

func (k *cluster) measure(ctx context.Context, c *corev1.PersistentVolumeClaim) (u usage, err error) {
	pods, err := k.cs.CoreV1().Pods(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: labelManaged + "=" + managed})
	if err != nil {
		return u, k.fail("measure the volume", err)
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if s := appStatus(p); s == nil || s.State.Running == nil || !slices.Contains(claims(p), c.Name) {
			continue
		}
		at := ""
		for _, v := range p.Spec.Volumes {
			for _, m := range p.Spec.Containers[0].VolumeMounts {
				if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == c.Name && m.Name == v.Name {
					at = m.MountPath
				}
			}
		}
		out, err := k.run(ctx, p, "df -Pk "+quoted(at)+"; df -Pi "+quoted(at)+" 2>/dev/null; true")
		if err != nil {
			return u, err
		}
		u, disk, ok := usageOf(out)
		size := uint64(max(0, c.Spec.Resources.Requests.Storage().Value())) //nolint:gosec // checked
		if ok && disk > 2*size {                                            // a folder of a larger disk (NFS, a local path), of which df tells everything
			if out, err = k.run(ctx, p, "du -sk "+quoted(at)+" 2>/dev/null; true"); err != nil {
				return usage{}, err
			}
			kib, _, _ := strings.Cut(strings.TrimSpace(out), "\t")
			n, err := strconv.ParseUint(kib, 10, 54)
			if err != nil {
				return usage{}, errors.New("the size of the volume's folder cannot be read")
			}
			u = usage{at: time.Now(), used: n << 10, free: min(size-min(size, n<<10), u.free)}
		}
		if ok {
			return u, nil
		}
	}
	return u, errors.New("nothing runs with this volume")
}

// usageOf reads df: kilobytes first, then files. disk is the size of the whole file system.
func usageOf(out string) (u usage, disk uint64, ok bool) {
	u.at = time.Now()
	n := 0
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 6 || !strings.HasSuffix(f[4], "%") && f[4] != "-" {
			continue
		}
		a, err1 := strconv.ParseUint(f[2], 10, 64)
		b, err2 := strconv.ParseUint(f[3], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		if n++; n == 1 {
			disk, _ = strconv.ParseUint(f[1], 10, 54)
			u.used, u.free, disk, ok = a<<10, b<<10, disk<<10, true
		} else {
			u.files = a
		}
	}
	return u, disk, ok
}

// ---- snapshots ----

func (d *driver) withSnapshots() (*cluster, error) {
	k, err := d.cluster()
	if err != nil {
		return nil, err
	}
	if k.cfg.SnapshotClass == "" {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("no snapshot class is set for Kubernetes volumes. Set one in Settings → Components, if the cluster has one: kubectl get volumesnapshotclass"))
	}
	return k, k.lost()
}

type stored struct {
	snapshot
	o *unstructured.Unstructured
}

func (k *cluster) snapshots(ctx context.Context) ([]stored, error) {
	spaces, err := k.withVolumes(ctx)
	if err != nil {
		return nil, err
	}
	var out []stored
	for _, ns := range spaces {
		var list *unstructured.UnstructuredList
		if err := k.inside(ctx, ns, func() (err error) {
			list, err = k.dyn.Resource(snapshotGVR).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: selector(k.labels())})
			return err
		}); err != nil {
			return nil, k.fail("list the snapshots", err)
		}
		for j := range list.Items {
			s := stored{o: &list.Items[j]}
			if s.o.GetDeletionTimestamp() == nil && json.Unmarshal([]byte(s.o.GetAnnotations()[annSnapshot]), &s.snapshot) == nil && s.ID != "" {
				out = append(out, s)
			}
		}
	}
	k.forget(ctx, out)
	return slices.DeleteFunc(out, func(s stored) bool { return s.Deleted }), nil
}

// forget removes the deleted snapshots no volume waits for any more.
func (k *cluster) forget(ctx context.Context, all []stored) {
	for _, s := range all {
		if s.Deleted {
			if wait, err := k.waitedFor(ctx, s); err == nil && !wait {
				_ = k.dyn.Resource(snapshotGVR).Namespace(s.o.GetNamespace()).Delete(ctx, s.o.GetName(), only(s.o))
			}
		}
	}
}

// waitedFor reports whether a volume made from the snapshot has no storage yet: it is filled only when a pod first uses it.
func (k *cluster) waitedFor(ctx context.Context, s stored) (bool, error) {
	list, err := k.cs.CoreV1().PersistentVolumeClaims(s.o.GetNamespace()).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(list.Items, func(c corev1.PersistentVolumeClaim) bool {
		return c.Spec.DataSource != nil && c.Spec.DataSource.Name == s.o.GetName() && c.Status.Phase != corev1.ClaimBound && c.DeletionTimestamp == nil
	}), nil
}

func (k *cluster) snapshot(ctx context.Context, id string) (*stored, error) {
	if !dir.ValidID(id) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is not a snapshot id", id))
	}
	all, err := k.snapshots(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].ID == id {
			return &all[i], nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("the cluster has no snapshot %s", id))
}

func (s snapshot) proto() *volumev1.VolumeSnapshot {
	return &volumev1.VolumeSnapshot{SnapshotId: s.ID, VolumeId: s.Volume, CreatedAtMs: s.CreatedMs, Labels: s.Labels, ReferencedBytes: s.Bytes}
}

func (d *driver) Snapshot(ctx context.Context, req *connect.Request[volumev1.SnapshotRequest]) (*connect.Response[volumev1.SnapshotResponse], error) {
	k, err := d.withSnapshots()
	if err != nil {
		return nil, err
	}
	if _, err := k.snapshot(ctx, req.Msg.SnapshotId); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("there is a snapshot %s already", req.Msg.SnapshotId))
	} else if connect.CodeOf(err) != connect.CodeNotFound {
		return nil, err
	}
	c, m, err := d.claim(ctx, k, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	wctx, cancel := context.WithTimeout(ctx, time.Duration(max(1, k.cfg.WaitSeconds))*time.Second)
	defer cancel()
	if class, err := k.class(ctx, ptr.Deref(c.Spec.StorageClassName, "")); err == nil && ptr.Deref(class.VolumeBindingMode, storagev1.VolumeBindingImmediate) == storagev1.VolumeBindingImmediate {
		for c.Status.Phase != corev1.ClaimBound && !done(wctx) { // it is being made just now
			sleep(wctx, 250*time.Millisecond)
			if c, _, err = d.claim(ctx, k, m.VolumeID); err != nil {
				return nil, err
			}
		}
	}
	if c.Status.Phase != corev1.ClaimBound {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the volume %s has no storage yet: the cluster makes it when a service first starts with it, so there is nothing to take a snapshot of. If one runs with it, look why: kubectl -n %s describe pvc %s", m.VolumeID, c.Namespace, c.Name))
	}
	s := snapshot{ID: req.Msg.SnapshotId, Volume: m.VolumeID, CreatedMs: time.Now().UnixMilli(), Labels: req.Msg.Labels, Bytes: m.SizeBytes}
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	// The cluster takes a while to let go of a deleted one, and its id may be used again at once: names never repeat.
	name := named(s.ID, 50) + "-" + random()
	res := k.dyn.Resource(snapshotGVR).Namespace(c.Namespace)
	labels := k.labels()
	labels[labelSnap] = labelValue(s.ID)
	o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "snapshot.storage.k8s.io/v1", "kind": "VolumeSnapshot",
		"metadata": map[string]any{"name": name, "namespace": c.Namespace},
		"spec":     map[string]any{"volumeSnapshotClassName": k.cfg.SnapshotClass, "source": map[string]any{"persistentVolumeClaimName": c.Name}}}}
	o.SetLabels(labels)
	o.SetAnnotations(map[string]string{annSnapshot: string(b)})
	if o, err = res.Create(ctx, o, metav1.CreateOptions{FieldManager: k.cfg.FieldManager}); err != nil {
		return nil, k.fail("take the snapshot", err)
	}
	for why := "it was not ready in time (Wait for the storage)"; ; sleep(wctx, 250*time.Millisecond) {
		x, err := res.Get(wctx, name, metav1.GetOptions{})
		if err == nil {
			if ok, _, _ := unstructured.NestedBool(x.Object, "status", "readyToUse"); ok {
				break
			}
			if msg, _, _ := unstructured.NestedString(x.Object, "status", "error", "message"); msg != "" {
				why = msg // the driver tries again, and this may pass
			}
		}
		if done(wctx) {
			_ = res.Delete(context.WithoutCancel(ctx), name, only(o))
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("the cluster could not take the snapshot: %s", clip(why, 500)))
		}
	}
	return connect.NewResponse(&volumev1.SnapshotResponse{SnapshotId: s.ID, CreatedAtMs: s.CreatedMs, Snapshot: s.proto()}), nil
}

func (d *driver) ListSnapshots(ctx context.Context, req *connect.Request[volumev1.ListSnapshotsRequest]) (*connect.Response[volumev1.ListSnapshotsResponse], error) {
	k, err := d.withSnapshots()
	if err != nil {
		return nil, err
	}
	all, err := k.snapshots(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(all, func(a, b stored) int { return int(b.CreatedMs - a.CreatedMs) })
	out := &volumev1.ListSnapshotsResponse{}
	for _, s := range all {
		if (req.Msg.VolumeId == "" || s.Volume == req.Msg.VolumeId) && matches(s.Labels, req.Msg.Labels) {
			out.Snapshots = append(out.Snapshots, s.proto())
		}
	}
	return connect.NewResponse(out), nil
}

func (d *driver) DeleteSnapshot(ctx context.Context, req *connect.Request[volumev1.DeleteSnapshotRequest]) (*connect.Response[volumev1.DeleteSnapshotResponse], error) {
	k, err := d.withSnapshots()
	if err != nil {
		return nil, err
	}
	s, err := k.snapshot(ctx, req.Msg.SnapshotId)
	if connect.CodeOf(err) == connect.CodeNotFound {
		return connect.NewResponse(&volumev1.DeleteSnapshotResponse{}), nil
	}
	if err != nil {
		return nil, err
	}
	res := k.dyn.Resource(snapshotGVR).Namespace(s.o.GetNamespace())
	wait, err := k.waitedFor(ctx, *s)
	if err != nil {
		return nil, k.fail("delete the snapshot", err)
	}
	if wait { // kept until that volume is filled, and listed no more
		s.Deleted = true
		b, _ := json.Marshal(s.snapshot)
		b, _ = json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{annSnapshot: string(b)}}})
		if _, err := res.Patch(ctx, s.o.GetName(), types.MergePatchType, b, metav1.PatchOptions{FieldManager: k.cfg.FieldManager}); err != nil {
			return nil, k.fail("delete the snapshot", err)
		}
	} else if err := res.Delete(ctx, s.o.GetName(), only(s.o)); err != nil && !apierrors.IsNotFound(err) {
		return nil, k.fail("delete the snapshot", err)
	}
	return connect.NewResponse(&volumev1.DeleteSnapshotResponse{}), nil
}

func (d *driver) Clone(ctx context.Context, req *connect.Request[volumev1.CloneRequest]) (*connect.Response[volumev1.CloneResponse], error) {
	v, err := d.from(ctx, req.Msg.SnapshotId, req.Msg.Spec)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.CloneResponse{Volume: v}), nil
}

func (d *driver) Restore(ctx context.Context, req *connect.Request[volumev1.RestoreRequest]) (*connect.Response[volumev1.RestoreResponse], error) {
	v, err := d.from(ctx, req.Msg.SnapshotId, req.Msg.Spec)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.RestoreResponse{Volume: v}), nil
}

func (d *driver) from(ctx context.Context, id string, spec *volumev1.VolumeSpec) (*volumev1.Volume, error) {
	k, err := d.withSnapshots()
	if err != nil {
		return nil, err
	}
	if err := asked(spec); err != nil {
		return nil, err
	}
	s, err := k.snapshot(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, _, err := d.claim(ctx, k, spec.VolumeId); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("there is a volume %s already", spec.VolumeId))
	} else if connect.CodeOf(err) != connect.CodeNotFound {
		return nil, err
	}
	env := envOf(spec.Labels)
	if spec.Labels[coreEnvironment] == "" {
		env = strings.TrimPrefix(s.o.GetNamespace(), k.cfg.NamespacePrefix)
	}
	ns, err := k.space(ctx, env, true)
	if err != nil {
		return nil, err
	}
	if ns != s.o.GetNamespace() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("a cluster can fill a volume from a snapshot only inside one environment, and this snapshot is of another. Restore it there, or use a backup, which goes everywhere"))
	}
	class, err := k.class(ctx, "")
	if err != nil {
		return nil, err
	}
	size := max(s.Bytes, spec.SizeBytes)
	if text, _, _ := unstructured.NestedString(s.o.Object, "status", "restoreSize"); text != "" { // the storage may have rounded it up, and gives no smaller one
		if q, err := resource.ParseQuantity(text); err == nil && q.Value() > 0 {
			size = max(size, uint64(q.Value())) //nolint:gosec // checked
		}
	}
	m, err := d.make(ctx, k, spec, size, &class.Name, &corev1.TypedLocalObjectReference{APIGroup: ptr.To(snapshotGVR.Group), Kind: "VolumeSnapshot", Name: s.o.GetName()}, ns)
	if err != nil {
		return nil, err
	}
	return m.Proto(claimKind), nil
}
