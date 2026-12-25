package kubernetes

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

const (
	unspecified = containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED
	pending     = containerv1.WorkloadState_WORKLOAD_STATE_PENDING
	creating    = containerv1.WorkloadState_WORKLOAD_STATE_CREATING
	running     = containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
	stopping    = containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
	exited      = containerv1.WorkloadState_WORKLOAD_STATE_EXITED
	failed      = containerv1.WorkloadState_WORKLOAD_STATE_FAILED

	killed = 137 // what a process that was taken away counts as: never 0, or nothing would start it again

	takenAway = "The cluster ended it: "
)

// stuck is how long after its end a pod on a silent node is waited for.
func (c Config) stuck() time.Duration { return time.Duration(max(1, c.StuckSecs)) * time.Second }

// taken: the cluster ended a replica that should run, and starts no other. That
// is a move, not a crash, so it is as if it was gone: the core then starts it
// again and counts no restart. Who waits for a task's end is told of it instead.
func taken(w *containerv1.Workload, labels map[string]string) bool {
	return w.State == exited && strings.HasPrefix(w.Message, takenAway) && labels["kild.deployment"] != "" && labels["kild.task"] == ""
}

// sight is what is known of one workload at one moment.
type sight struct {
	job       *batchv1.Job
	pods      []*corev1.Pod // of this Job only
	why       string        // what the Job controller or the storage says is in the way
	pullSince time.Time     // when pulling first failed
	cfg       Config
	now       time.Time
}

func jobDone(j *batchv1.Job) (at time.Time, done, good bool) {
	for _, c := range j.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) {
			return c.LastTransitionTime.Time, true, c.Type == batchv1.JobComplete
		}
	}
	return time.Time{}, false, false
}

// pick is the pod that counts: one that is not on its way out, else the newest.
func pick(pods []*corev1.Pod) (p *corev1.Pod) {
	for _, x := range pods {
		switch {
		case p == nil, p.DeletionTimestamp != nil && x.DeletionTimestamp == nil:
			p = x
		case (p.DeletionTimestamp == nil) == (x.DeletionTimestamp == nil) && x.CreationTimestamp.After(p.CreationTimestamp.Time):
			p = x
		}
	}
	return p
}

func appStatus(p *corev1.Pod) *corev1.ContainerStatus {
	for i := range p.Status.ContainerStatuses {
		if p.Status.ContainerStatuses[i].Name == container {
			return &p.Status.ContainerStatuses[i]
		}
	}
	return nil
}

func condition(p *corev1.Pod, t corev1.PodConditionType) *corev1.PodCondition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == t {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

// disrupted says why the cluster itself took the pod away, "" when it did not.
func disrupted(p *corev1.Pod) string {
	c := condition(p, corev1.DisruptionTarget)
	if c == nil || c.Status != corev1.ConditionTrue {
		return ""
	}
	switch c.Reason {
	case "EvictionByEvictionAPI":
		return "its node is being emptied"
	case "PreemptionByScheduler":
		return "something more important needed its place"
	case "TerminationByKubelet":
		return "its node was short of memory or disk, or shut down"
	case "DeletionByTaintManager":
		return "its node stopped answering"
	}
	return "reason: " + clip(c.Reason+" "+c.Message, 200)
}

// describe says what a workload's state is. It has no side effects: whatever
// it cannot know is said as unspecified, on which the core does nothing.
func describe(s sight) *containerv1.Workload {
	j := s.job
	w := &containerv1.Workload{Handle: handleOf(j.Namespace, j.Name), WorkloadId: j.Annotations[annWorkload], CreatedAtMs: j.CreationTimestamp.UnixMilli()}
	stopped := j.Annotations[annStop] != ""
	doneAt, done, _ := jobDone(j)
	end := func(state containerv1.WorkloadState, code int32, at time.Time, msg string) *containerv1.Workload {
		w.State, w.ExitCode, w.Message = state, code, msg
		if !at.IsZero() {
			w.FinishedAtMs = at.UnixMilli()
		}
		return w
	}
	p := pick(s.pods)
	if p == nil {
		switch {
		case done && stopped:
			return end(exited, killed, doneAt, "")
		case done:
			return end(exited, killed, doneAt, "Its pod was removed from the cluster, not by Kild. Look for who: kubectl -n "+j.Namespace+" get events")
		case stopped:
			return end(exited, killed, s.now, "It was stopped before it ran")
		case s.why != "" && denied(s.why):
			return end(failed, 0, time.Time{}, "The cluster refused the pod: "+s.why)
		case s.why != "":
			w.State, w.Message = pending, s.why
			return w
		}
		w.State = creating
		return w
	}
	cs := appStatus(p)
	if cs != nil && cs.State.Running != nil {
		w.StartedAtMs = cs.State.Running.StartedAt.UnixMilli()
	}
	moved := disrupted(p)
	if cs != nil && cs.State.Terminated != nil {
		t := cs.State.Terminated
		w.StartedAtMs = t.StartedAt.UnixMilli()
		w.OomKilled = t.Reason == "OOMKilled"
		switch {
		case stopped:
			return end(exited, t.ExitCode, t.FinishedAt.Time, "")
		case moved != "" && !done:
			w.State, w.Message = pending, "The cluster is moving it: "+moved
			return w
		case moved != "", p.DeletionTimestamp != nil:
			// It ended well when it was told to, so the Job counts it as finished and starts no other. Kild does.
			code := t.ExitCode
			if code == 0 {
				code = killed
			}
			return end(exited, code, t.FinishedAt.Time, takenAway+cmp.Or(moved, "its pod was removed, not by Kild"))
		case t.Reason == "StartError" || t.Reason == "ContainerCannotRun":
			return end(failed, t.ExitCode, t.FinishedAt.Time, "Could not start: "+clip(t.Message, 500))
		}
		msg := ""
		if w.OomKilled {
			msg = "It used more memory than its limit"
		}
		return end(exited, t.ExitCode, t.FinishedAt.Time, msg)
	}
	if p.DeletionTimestamp != nil && s.now.After(p.DeletionTimestamp.Add(s.cfg.stuck())) {
		// Its node does not confirm that it ended. It may run on, unseen.
		if len(claims(p)) == 0 {
			return end(failed, killed, p.DeletionTimestamp.Time, "Its node "+p.Spec.NodeName+" stopped answering")
		}
		w.State = unspecified
		w.Message = "Its node " + p.Spec.NodeName + " stopped answering, and it may still write its volume, so Kild starts no second one. " +
			"If the machine is really off, say so to the cluster, and it moves: kubectl delete node " + p.Spec.NodeName
		return w
	}
	switch p.Status.Phase {
	case corev1.PodFailed, corev1.PodSucceeded: // ended before its container had a status: evicted while waiting, or out of time
		if stopped || done {
			return end(exited, killed, doneAt, cmp.Or(p.Status.Message, moved))
		}
		w.State, w.Message = pending, "The cluster is moving it: "+cmp.Or(moved, p.Status.Message)
		return w
	}
	if stopped {
		w.State = stopping
		return w
	}
	if cs != nil && cs.State.Running != nil {
		w.State = running
		w.Pull = pulled(p, "")
		if moved != "" {
			w.Message = "The cluster is about to move it: " + moved
		}
		h := s.job.Spec.Template.Spec.Containers[0]
		switch {
		case h.ReadinessProbe == nil && h.StartupProbe == nil:
		case cs.Ready:
			w.Health = containerv1.Health_HEALTH_HEALTHY
		case h.ReadinessProbe != nil && s.now.After(late(h.ReadinessProbe, cs.State.Running.StartedAt.Time, s.job)):
			w.Health = containerv1.Health_HEALTH_UNHEALTHY
		default:
			w.Health = containerv1.Health_HEALTH_STARTING
		}
		return w
	}
	if cs != nil && cs.State.Waiting != nil {
		wt := cs.State.Waiting
		text := clip(wt.Message, 500)
		switch wt.Reason {
		case "ImagePullBackOff", "ErrImagePull", "RegistryUnavailable", "ImageInspectError", "SignatureValidationFailed":
			why := "Could not pull the image: " + text
			w.State, w.Message, w.Pull = creating, why, pulled(p, text)
			if !s.pullSince.IsZero() && s.now.After(s.pullSince.Add(time.Duration(s.cfg.PullGraceSecs)*time.Second)) {
				w.State = failed
				w.Message += ". " + pullFix(text)
				w.Pull.Error += ". " + pullFix(text) // what the core shows
			}
			return w
		case "InvalidImageName", "ErrImageNeverPull":
			return end(failed, 0, time.Time{}, "The image cannot be used: "+text)
		case "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
			if strings.Contains(text, "couldn't find") || strings.Contains(text, `secret "`) || strings.Contains(text, "context deadline") {
				w.State, w.Message = creating, text // the Secret is a moment behind, or the node is slow
				return w
			}
			if strings.Contains(text, "runAsNonRoot") {
				text += ". " + rootFix
			}
			return end(failed, 0, time.Time{}, "Could not start: "+text)
		}
		w.State, w.Message = creating, s.why
		if s.why == "" { // else it is not the image it waits for
			w.Pull = pulled(p, "")
		}
		return w
	}
	if c := condition(p, corev1.PodScheduled); c != nil && c.Status == corev1.ConditionFalse {
		w.State, w.Message = pending, "No node can take it yet: "+clip(c.Message, 500)
		if s.why != "" {
			w.Message += ". " + s.why
		}
		return w
	}
	w.State, w.Message = creating, s.why
	return w
}

// late is when a readiness check that does not pass counts as failed.
func late(p *corev1.Probe, started time.Time, j *batchv1.Job) time.Time {
	grace := time.Duration(0)
	if d, err := time.ParseDuration(j.Annotations[annStart]); err == nil {
		grace = d
	}
	return started.Add(grace + time.Duration(p.FailureThreshold*(p.PeriodSeconds+p.TimeoutSeconds))*time.Second)
}

// pulled is the pull as far as the cluster tells: no layers and no bytes, only that it goes on.
func pulled(p *corev1.Pod, failure string) *containerv1.ImagePull {
	out := &containerv1.ImagePull{Ref: p.Spec.Containers[0].Image, Phase: "downloading", Error: failure}
	if p.Status.StartTime != nil {
		out.StartedAtMs = p.Status.StartTime.UnixMilli()
	}
	cs := appStatus(p)
	if failure != "" {
		out.Phase = "failed"
	} else if cs != nil && cs.State.Running != nil {
		out.Phase, out.FinishedAtMs = "done", cs.State.Running.StartedAt.UnixMilli()
	}
	return out
}

func pullFix(text string) string {
	l := strings.ToLower(text)
	switch {
	case strings.Contains(l, "unauthorized"), strings.Contains(l, "denied"), strings.Contains(l, "authentication"), strings.Contains(l, "403"), strings.Contains(l, "401"):
		return "If the image is private, add its login to Registry logins of the Kubernetes component; else check its name"
	case strings.Contains(l, "not found"), strings.Contains(l, "manifest unknown"):
		return "Check the image's name and tag"
	case strings.Contains(l, "no match for platform"):
		return "The image is not built for the node's architecture"
	case strings.Contains(l, "toomanyrequests"), strings.Contains(l, "rate limit"):
		return "The registry limits how often it is asked: add a login to Registry logins of the Kubernetes component"
	case strings.Contains(l, "server gave http response"), strings.Contains(l, "x509"), strings.Contains(l, "certificate"):
		return "The nodes want a registry with a valid certificate: put a domain with HTTPS in front of it"
	}
	return "Check that the cluster's nodes reach the registry"
}

// denied tells a rule that says no from a want that may pass (a quota, a webhook that does not answer).
func denied(why string) bool {
	l := strings.ToLower(why)
	if strings.Contains(l, "exceeded quota") || strings.Contains(l, "failed calling webhook") || strings.Contains(l, "error looking up service account") { // the last: a namespace made just now
		return false
	}
	return strings.Contains(l, "forbidden") || strings.Contains(l, "denied") || strings.Contains(l, "invalid")
}

func claims(p *corev1.Pod) (out []string) {
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			out = append(out, v.PersistentVolumeClaim.ClaimName)
		}
	}
	return out
}

// waiting reports whether time or an event may change a workload that no object change will tell about.
func waiting(w *containerv1.Workload) bool {
	return w.State != exited && w.State != failed && (w.State != running || w.Health == containerv1.Health_HEALTH_STARTING)
}

func about(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
