package deploy_test

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func (w *world) setSpec(spec string) {
	w.doc.Resources[w.resID].Spec = json.RawMessage(spec)
}

func (w *world) set(key string, v any) {
	must(w.t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""))
}

// TestFileMounts: typed templates, variable and shared sources, and a
// sealed file reach the workload rendered; the sealed one never sits in
// the snapshot in plaintext.
func TestFileMounts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	r := w.doc.Resources[w.resID]
	r.Variables = map[string]domain.Variable{"GREETING": {Value: "hello"}, "CERT": {Value: "-----BEGIN-----"}}
	sealed, err := vars.Seal(w.ctx, w.st.Sealer(), w.st, w.proj.ID, w.env.ID, w.resID, "file:file_key", "top-secret")
	must(t, err)
	off := false
	w.doc.SharedFiles = map[string]domain.SharedFile{"common.conf": {Content: "shared ${{ GREETING }}", Template: &off}}
	r.Files = []domain.FileMount{
		{ID: "file_a", Path: "/etc/app/app.conf", Content: "greeting=${{ GREETING }} port=${{ PORT }}"},
		{ID: "file_b", Path: "/etc/ssl/cert.pem", Variable: "CERT", Mode: 0o400},
		{ID: "file_c", Path: "/etc/common.conf", Shared: "common.conf"},
		{ID: "file_key", Path: "/run/key", Content: sealed, Sealed: true},
	}
	d := w.waitState(w.deploy("files").ID, domain.DeployActive, 15*time.Second)
	if raw := string(d.Snapshot); strings.Contains(raw, "top-secret") {
		t.Fatalf("the sealed file is in the snapshot in plaintext")
	}
	ws := w.workloads(d.ID)
	if len(ws) == 0 {
		t.Fatal("no workloads")
	}
	got := map[string]string{}
	modes := map[string]uint32{}
	for _, f := range ws[0].Spec.Files {
		got[f.Path], modes[f.Path] = string(f.Content), f.Mode
	}
	want := map[string]string{
		"/etc/app/app.conf": "greeting=hello port=8080",
		"/etc/ssl/cert.pem": "-----BEGIN-----",
		"/etc/common.conf":  "shared ${{ GREETING }}", // template off
		"/run/key":          "top-secret",
	}
	for p, v := range want {
		if got[p] != v {
			t.Errorf("%s = %q, want %q", p, got[p], v)
		}
	}
	if modes["/etc/ssl/cert.pem"] != 0o400 || modes["/etc/app/app.conf"] != 0o444 {
		t.Errorf("modes %v", modes)
	}
}

// TestPreDeployFailureStopsDeploy: a failing pre-deploy command fails the
// new deployment with its exit code before any replica starts; the running
// one keeps serving. A passing one lets the deploy through.
func TestPreDeployFailureStopsDeploy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.fake.task_runtime", 50)
	w.boot(nil)
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},
		"config":{"healthcheckPath":"/health","replicas":2,"domains":[{"host":"` + host + `","port":8080}],"preDeployCommand":"bun run migrate; exit 3"}}`)
	v2 := w.waitState(w.deploy("v2").ID, domain.DeployFailed, 15*time.Second)
	if !strings.Contains(v2.Message, "exited with code 3") || !strings.Contains(v2.Message, "keeps serving") {
		t.Fatalf("message %q", v2.Message)
	}
	for _, x := range w.workloads(v2.ID) {
		if x.Spec.GetLabels()[deploy.LabelCron] == "" {
			t.Fatalf("a replica of the failed deployment started: %s", x.WorkloadId)
		}
	}
	if cur, _ := w.st.GetDeployment(w.ctx, v1.ID); cur.State != domain.DeployActive {
		t.Fatalf("v1 is %s, want still active", cur.State)
	}
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},
		"config":{"healthcheckPath":"/health","replicas":2,"domains":[{"host":"` + host + `","port":8080}],"preDeployCommand":"bun run migrate"}}`)
	v3 := w.waitState(w.deploy("v3").ID, domain.DeployActive, 15*time.Second)
	w.converged(v3, v1)
}

// TestCronRunNowOverlapHistory: Run now runs at once; a scheduled firing
// while it runs is skipped (overlap skip); both are in the history.
func TestCronRunNowOverlapHistory(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.fake.task_runtime", 1500)
	w.boot(nil)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"cronSchedule":"0 0 1 1 *"}}`)
	d := w.waitState(w.deploy("cron").ID, domain.DeployActive, 15*time.Second)
	var run *deploy.CronRun
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) (err error) {
		run, err = w.engine().RunCronNow(w.ctx, tx, w.env.ID, w.resID)
		return err
	}))
	// Wait for the manual run to be going, then fire the schedule.
	history := func() []deploy.CronRun {
		h, err := w.engine().CronHistory(w.ctx, w.proj.ID, w.env.ID, w.resID)
		must(t, err)
		return h
	}
	waitRun := func(id, status string) deploy.CronRun {
		for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
			for _, r := range history() {
				if r.ID == id && r.Status == status {
					return r
				}
			}
		}
		t.Fatalf("run %s never reached %s: %+v", id, status, history())
		return deploy.CronRun{}
	}
	waitRun(run.ID, "running")
	at := time.Now().Unix()
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) error {
		_, err := jobs.Enqueue(w.ctx, tx, w.cfg, deploy.JobCron, map[string]any{"deploymentId": d.ID, "at": at})
		return err
	}))
	skipped := false
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && !skipped; time.Sleep(30 * time.Millisecond) {
		for _, r := range history() {
			skipped = skipped || (r.Trigger == "schedule" && r.Status == "skipped")
		}
	}
	if !skipped {
		t.Fatalf("the overlapping firing was not skipped: %+v", history())
	}
	done := waitRun(run.ID, "succeeded")
	if done.Trigger != "manual" || done.ExitCode == nil || *done.ExitCode != 0 {
		t.Fatalf("manual run %+v", done)
	}
}

// TestSleepAndWake: an idle service sleeps (routes move to the activator,
// replicas stop) and a request to the activator wakes it.
func TestSleepAndWake(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.sleep.idle_timeout", 10_000)
	w.boot(nil)
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},
		"config":{"healthcheckPath":"/health","replicas":2,"sleepWhenIdle":true,"sleepAfter":0.2,"domains":[{"host":"` + host + `","port":8080}]}}`)
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	must(t, w.engine().CheckIdle(w.ctx)) // first sight
	time.Sleep(300 * time.Millisecond)
	must(t, w.engine().CheckIdle(w.ctx))
	w.waitState(d.ID, domain.DeploySleeping, 10*time.Second)
	var addr string
	for end := time.Now().Add(5 * time.Second); addr == "" && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		for _, e := range w.spy.endpoints() {
			if e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR {
				addr = e.Address
			}
		}
	}
	if addr == "" {
		t.Fatalf("no activator endpoint: %v", w.spy.endpoints())
	}
	for end := time.Now().Add(5 * time.Second); len(w.workloads(d.ID)) > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("replicas still there while sleeping")
		}
	}
	// The fake backend has no real network, so the replayed request cannot
	// connect after the wake: only the wake itself is checked here.
	got := make(chan string, 1)
	go func() {
		c := &http.Client{Timeout: 3 * time.Second}
		res, err := c.Get("http://" + addr + "/hello")
		if err != nil {
			got <- err.Error()
			return
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		got <- res.Header.Get("X-Kild-Wake") + " " + string(body)
	}()
	w.waitState(d.ID, domain.DeployActive, 10*time.Second)
	if n := len(w.workloads(d.ID)); n != 2 {
		t.Fatalf("%d replicas after waking, want 2", n)
	}

	// Who did it is kept (D461): traffic above, a person here.
	me := store.WithActor(w.ctx, "usr_me")
	_, err := w.engine().SleepResource(me, d.EnvironmentID, d.ResourceID)
	must(t, err)
	_, err = w.engine().WakeNow(me, d.EnvironmentID, d.ResourceID)
	must(t, err)
	ts, err := w.st.ListDeploymentTransitions(w.ctx, d.ID)
	must(t, err)
	var by []string
	for _, x := range ts {
		if x.To == domain.DeploySleeping || x.From == domain.DeploySleeping {
			by = append(by, x.ActorID)
		}
	}
	slices.Sort(by)
	if got := strings.Join(by, " "); got != "system system usr_me usr_me" {
		t.Errorf("slept and woken by %q", got)
	}
}

// TestL4Routes: TCP and UDP ports become L4 routes over every replica, and
// sticky sessions reach the HTTP route.
func TestL4Routes(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},
		"config":{"replicas":3,"stickySessions":true,"domains":[{"kind":"generated","host":"` + host + `","port":8080},
		{"kind":"tcp","host":"tcp.test","port":5432,"publicPort":15432},{"kind":"udp","host":"udp.test","port":5353,"publicPort":15353}]}}`)
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	tables, err := w.engine().RouteTables(w.ctx)
	must(t, err)
	tb := tables[w.inst["n"]]
	protos := map[string]int{}
	for _, r := range tb.L4Routes {
		protos[r.Protocol] = len(r.Endpoints)
		for _, e := range r.Endpoints {
			if e.DeploymentId != d.ID {
				t.Fatalf("endpoint of %s", e.DeploymentId)
			}
		}
	}
	if protos["tcp"] != 3 || protos["udp"] != 3 {
		t.Fatalf("L4 endpoints by protocol %v, want 3 tcp and 3 udp", protos)
	}
	if len(tb.HttpRoutes) != 1 || !tb.HttpRoutes[0].Sticky || len(tb.HttpRoutes[0].Endpoints) != 3 {
		t.Fatalf("http routes %v", tb.HttpRoutes)
	}
}

// TestDomainTargetPorts (D73): web domains are grouped by target port, those
// without one on the service's PORT under the route id they always had.
func TestDomainTargetPorts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},
		"config":{"domains":[{"kind":"generated","host":"` + host + `","port":8080},
		{"kind":"custom","host":"console.test","targetPort":9001},{"kind":"custom","host":"api.test","targetPort":8080},
		{"kind":"tcp","port":7000,"publicPort":17000},{"kind":"tcp","port":7000,"publicPort":17001}]}}`) // two public ports to one port of the app
	w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	tables, err := w.engine().RouteTables(w.ctx)
	must(t, err)
	got := map[string]string{}
	for _, r := range tables[w.inst["n"]].HttpRoutes {
		if len(r.Endpoints) == 0 || !strings.HasSuffix(r.Endpoints[0].Address, ":"+strings.TrimPrefix(r.Id, w.resID+":")) {
			t.Fatalf("route %s endpoints %v", r.Id, r.Endpoints)
		}
		got[r.Id] = strings.Join(r.Hosts, ",")
	}
	want := map[string]string{w.resID + ":8080": host + ",api.test", w.resID + ":9001": "console.test"}
	if len(got) != len(want) || got[w.resID+":8080"] != want[w.resID+":8080"] || got[w.resID+":9001"] != want[w.resID+":9001"] {
		t.Fatalf("routes %v, want %v", got, want)
	}
}
