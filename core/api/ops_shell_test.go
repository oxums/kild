package api_test

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// deployed stages one service, applies with deploy and waits until a replica runs.
func deployed(t *testing.T, owner *client, envID, name string) string {
	t.Helper()
	resID, _ := owner.stageService(envID, name)
	owner.ok("POST", "/v1/environments/"+envID+"/changeset/apply", map[string]any{"message": "Add " + name, "deploy": true}, nil)
	eventually(t, name+" running", func() bool {
		var r struct {
			Replicas []struct{ Handle string }
			Shell    bool
			Files    bool
		}
		res := owner.do("GET", "/v1/resources/"+resID+"/replicas", nil, &r)
		return res.StatusCode == 200 && len(r.Replicas) > 0 && r.Shell && r.Files
	})
	return resID
}

// raw sends a request with a raw body through the client's cookie jar.
func (c *client) raw(method, path string, body io.Reader) (*http.Response, []byte) {
	c.h.t.Helper()
	req, _ := http.NewRequest(method, c.h.srv.URL+path, body)
	for k, v := range c.hdr {
		req.Header[k] = v
	}
	res, err := c.hc.Do(req)
	if err != nil {
		c.h.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

func TestFileBrowserThroughAPI(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("files")
	resID := deployed(t, owner, p.Environment.ID, "web")
	fs := "/v1/resources/" + resID + "/fs"

	var ls struct {
		Entries []struct {
			Name  string
			IsDir bool
		}
		Target struct {
			Kind      string
			Ephemeral bool
		}
	}
	owner.ok("GET", fs+"?path=/", nil, &ls)
	names := map[string]bool{}
	for _, e := range ls.Entries {
		names[e.Name] = e.IsDir
	}
	if !names["app"] || ls.Target.Kind != "service" || !ls.Target.Ephemeral {
		t.Fatalf("root listing %+v", ls)
	}

	owner.ok("POST", fs+"/mkdir", map[string]any{"path": "/app/data/sub", "parents": true}, nil)
	res, body := owner.raw("PUT", fs+"/upload?path=/app/data/a.txt", strings.NewReader("hello"))
	if res.StatusCode != 200 {
		t.Fatalf("upload %d %s", res.StatusCode, body)
	}
	// A second plain upload must not clobber it.
	if res, body = owner.raw("PUT", fs+"/upload?path=/app/data/a.txt", strings.NewReader("x")); res.StatusCode != 409 {
		t.Fatalf("re-upload without overwrite %d %s", res.StatusCode, body)
	}
	// Resumable: append from the right offset; a wrong offset says where to go on.
	if res, body = owner.raw("PUT", fs+"/upload?path=/app/data/a.txt&offset=5", strings.NewReader(" world")); res.StatusCode != 200 {
		t.Fatalf("resume %d %s", res.StatusCode, body)
	}
	if res, _ = owner.raw("PUT", fs+"/upload?path=/app/data/a.txt&offset=3", strings.NewReader("!")); res.StatusCode != 409 || res.Header.Get("Upload-Offset") != "11" {
		t.Fatalf("bad offset %d %q", res.StatusCode, res.Header.Get("Upload-Offset"))
	}

	res, body = owner.raw("GET", fs+"/download?path=/app/data/a.txt&inline=true", nil)
	if res.StatusCode != 200 || string(body) != "hello world" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("download %d %q %v", res.StatusCode, body, res.Header)
	}
	mod := res.Header.Get("X-File-Modified-Ms")
	if res, body = owner.raw("GET", fs+"/download?path=/app/data/a.txt&offset=6&length=3", nil); string(body) != "wor" {
		t.Fatalf("range %d %q", res.StatusCode, body)
	}

	// Editing checks that nobody wrote the file since it was opened.
	stale, _ := strconv.ParseInt(mod, 10, 64)
	if res, body = owner.raw("PUT", fs+"/upload?path=/app/data/a.txt&expectModifiedMs="+strconv.FormatInt(stale-1000, 10), strings.NewReader("edit")); res.StatusCode != 412 {
		t.Fatalf("stale edit %d %s", res.StatusCode, body)
	}
	if res, body = owner.raw("PUT", fs+"/upload?path=/app/data/a.txt&expectModifiedMs="+mod, strings.NewReader("edited")); res.StatusCode != 200 {
		t.Fatalf("edit %d %s", res.StatusCode, body)
	}

	owner.ok("POST", fs+"/rename", map[string]any{"from": "/app/data/a.txt", "to": "/app/data/b.txt"}, nil)
	var st struct{ Size int }
	owner.ok("GET", fs+"/stat?path=/app/data/b.txt", nil, &st)
	if st.Size != len("edited") {
		t.Fatalf("stat %+v", st)
	}
	owner.fails(404, "not_found", "GET", fs+"/stat?path=/app/data/a.txt", nil)
	// Escapes stay inside the workload's root.
	owner.fails(404, "not_found", "GET", fs+"/stat?path=/../../../../etc/shadow-kild-none", nil)

	// The folder downloads as a tar.gz holding the file.
	res, body = owner.raw("GET", fs+"/download?path=/app/data", nil)
	if res.StatusCode != 200 {
		t.Fatalf("folder download %d", res.StatusCode)
	}
	zr, err := gzip.NewReader(strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for tr := tar.NewReader(zr); ; {
		hd, err := tr.Next()
		if err != nil {
			break
		}
		found = found || strings.HasSuffix(hd.Name, "b.txt")
	}
	if !found {
		t.Fatal("b.txt not in the folder archive")
	}

	owner.fails(428, "", "DELETE", fs+"?path=/app/data&recursive=true", nil)
	owner.fails(409, "precondition", "DELETE", fs+"?path=/app/data&confirm=true", nil)
	owner.fails(400, "", "DELETE", fs+"?path=/&recursive=true&confirm=true", nil)
	owner.ok("DELETE", fs+"?path=/app/data&recursive=true&confirm=true", nil, nil)
	owner.fails(404, "not_found", "GET", fs+"/stat?path=/app/data", nil)

	// Read-only mode turns every write away with the setting to change.
	owner.ok("PUT", "/v1/config/instance/files.read_only", map[string]any{"value": true}, nil)
	owner.fails(403, "", "POST", fs+"/mkdir", map[string]any{"path": "/app/x"})
}

// shellSocket opens the resource's terminal socket with the client's cookies.
func (c *client) shellSocket(resID, query string) *websocket.Conn {
	c.h.t.Helper()
	u, _ := url.Parse(c.h.srv.URL)
	hdr := http.Header{}
	for _, ck := range c.hc.Jar.Cookies(u) {
		hdr.Add("Cookie", ck.Name+"="+ck.Value)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(c.h.srv.URL, "http")+"/v1/resources/"+resID+"/shell?"+query, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		c.h.t.Fatal(err)
	}
	c.h.t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

type shellMsg struct {
	Type, ID, Shell, ErrorCode, Detail string
	Offset                             int64
	Resumed                            bool
	Code                               *int32
}

// readUntil reads frames until the terminal output contains want; it returns the
// control messages seen and the output.
func readUntil(t *testing.T, conn *websocket.Conn, want string) ([]shellMsg, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var msgs []shellMsg
	var out strings.Builder
	for !strings.Contains(out.String(), want) {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q (got %q, %+v): %v", want, out.String(), msgs, err)
		}
		if typ == websocket.MessageBinary {
			out.Write(b)
			continue
		}
		var m shellMsg
		_ = json.Unmarshal(b, &m)
		msgs = append(msgs, m)
		if m.Type == "error" {
			t.Fatalf("socket error %+v", m)
		}
	}
	return msgs, out.String()
}

func TestShellThroughAPI(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shell")
	resID := deployed(t, owner, p.Environment.ID, "web")

	conn := owner.shellSocket(resID, "cols=100&rows=30")
	msgs, _ := readUntil(t, conn, ":/app# ")
	if len(msgs) == 0 || msgs[0].Type != "session" || msgs[0].ID == "" || msgs[0].Shell != "/bin/bash" {
		t.Fatalf("session message %+v", msgs)
	}
	sid := msgs[0].ID
	ctx := context.Background()
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":120,"rows":40}`))
	_ = conn.Write(ctx, websocket.MessageBinary, []byte("echo kild-hi\r"))
	_, out := readUntil(t, conn, "kild-hi\r\n")
	if !strings.Contains(out, "kild-hi") {
		t.Fatal(out)
	}

	var sessions []struct{ ID, Source string }
	owner.ok("GET", "/v1/me/shell-sessions", nil, &sessions)
	if len(sessions) != 1 || sessions[0].ID != sid || sessions[0].Source != "web" {
		t.Fatalf("sessions %+v", sessions)
	}

	// Drop the socket: the shell lives on and a reconnect replays from offset 0.
	_ = conn.CloseNow()
	again := owner.shellSocket(resID, "session="+sid+"&offset=0")
	msgs, out = readUntil(t, again, "kild-hi")
	if msgs[0].Type != "session" || !msgs[0].Resumed || msgs[0].ID != sid || msgs[0].Offset != 0 {
		t.Fatalf("resume %+v", msgs)
	}
	if !strings.Contains(out, "root@") {
		t.Fatalf("replay %q", out)
	}

	// Ending it from the API closes the shell and the socket hears why.
	owner.ok("DELETE", "/v1/me/shell-sessions/"+sid, nil, nil)
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sawEnd := false
	for {
		typ, b, err := again.Read(rctx)
		if err != nil {
			break
		}
		if typ == websocket.MessageText && (strings.Contains(string(b), `"exit"`) || strings.Contains(string(b), `"detached"`)) {
			sawEnd = true
		}
	}
	if !sawEnd {
		t.Fatal("no exit message after ending the session")
	}
	owner.ok("GET", "/v1/me/shell-sessions", nil, &sessions)
	if len(sessions) != 0 {
		t.Fatalf("sessions after end %+v", sessions)
	}

	// A deployer may look but not get a shell.
	dep := h.user(owner, "dep@example.com", "user")
	var who struct{ User struct{ ID string } }
	dep.ok("GET", "/v1/session", nil, &who)
	owner.ok("PUT", "/v1/workspaces/"+p.Project.WorkspaceID+"/members/"+who.User.ID, map[string]any{"role": "deployer"}, nil)
	c := dep.shellSocket(resID, "")
	_, b, err := c.Read(rctx)
	if err != nil || !strings.Contains(string(b), `"error"`) {
		t.Fatalf("deployer shell: %s %v", b, err)
	}
	dep.ok("GET", "/v1/resources/"+resID+"/fs?path=/app", nil, nil)
	dep.fails(403, "", "POST", "/v1/resources/"+resID+"/fs/mkdir", map[string]any{"path": "/app/nope"})
}

func TestBulkThroughAPI(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("bulk")
	a := deployed(t, owner, p.Environment.ID, "api")
	bulk := "/v1/environments/" + p.Environment.ID + "/bulk"

	type out struct {
		Succeeded, Failed int
		Results           []struct {
			ResourceID, Code string
			OK               bool
		}
		Changeset *struct{ ID string }
	}
	var o out
	owner.ok("POST", bulk, map[string]any{"action": "restart", "resourceIds": []string{a, a, "res_nope"}}, &o)
	if o.Succeeded != 1 || o.Failed != 1 || len(o.Results) != 2 || o.Results[1].Code != "not_found" {
		t.Fatalf("restart %+v", o)
	}
	owner.fails(428, "", "POST", bulk, map[string]any{"action": "stop", "resourceIds": []string{a}})
	owner.ok("POST", bulk, map[string]any{"action": "stop", "resourceIds": []string{a}, "confirm": true}, &o)
	if o.Succeeded != 1 {
		t.Fatalf("stop %+v", o)
	}
	owner.ok("POST", bulk, map[string]any{"action": "redeploy", "resourceIds": []string{a}}, &o)
	if o.Succeeded != 1 {
		t.Fatalf("redeploy %+v", o)
	}
	owner.ok("POST", bulk, map[string]any{"action": "delete", "resourceIds": []string{a}, "confirm": true}, &o)
	if o.Succeeded != 1 || o.Changeset == nil {
		t.Fatalf("delete %+v", o)
	}
}

// A bulk delete takes what was never deployed from your own draft at once, leaves another person's draft alone, and one
// that fails does not hide that the others are staged: the dashboard tells staged from gone by the changeset.
func TestBulkDeleteTakesWhatWasNeverDeployed(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("bulk")
	base := "/v1/environments/" + p.Environment.ID
	kept, _ := owner.stageService(p.Environment.ID, "kept")
	twice, _ := owner.stageService(p.Environment.ID, "twice")
	owner.ok("POST", base+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.ok("POST", base+"/changeset/changes", map[string]any{"op": "delete", "resourceId": twice}, nil)
	fresh, _ := owner.stageService(p.Environment.ID, "fresh")

	other := h.user(owner, "other@example.com", "user")
	var who struct{ User struct{ ID string } }
	other.ok("GET", "/v1/session", nil, &who)
	owner.ok("PUT", "/v1/workspaces/"+p.Project.WorkspaceID+"/members/"+who.User.ID, map[string]any{"role": "member"}, nil)
	theirs, _ := other.stageService(p.Environment.ID, "theirs")

	var o struct {
		Results []struct {
			ResourceID string
			OK         bool
		}
		Changeset changeset
	}
	owner.ok("POST", base+"/bulk", map[string]any{"action": "delete", "resourceIds": []string{kept, fresh, theirs, twice}, "confirm": true}, &o)
	for _, r := range o.Results {
		if want := r.ResourceID == kept || r.ResourceID == fresh; r.OK != want {
			t.Errorf("%s: ok is %v: %+v", r.ResourceID, r.OK, o.Results)
		}
	}
	left := map[string]string{}
	for _, c := range o.Changeset.Changes {
		left[c.ResourceID] = c.Op
	}
	if len(left) != 2 || left[kept] != "delete" || left[twice] != "delete" {
		t.Errorf("the draft after it: %+v", o.Changeset.Changes)
	}
	var cs changeset
	other.ok("GET", base+"/changeset", nil, &cs)
	if len(cs.Changes) != 1 || cs.Changes[0].ResourceID != theirs {
		t.Errorf("the other person's draft: %+v", cs.Changes)
	}
}
