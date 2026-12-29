package api_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// What the dashboard asks while somebody moves through it never carries a function's code (D455); without code=false the answers stay whole.
func TestFunctionWithoutCode(t *testing.T) {
	h, runner := artifactHarness(t)
	owner := h.setupOwner()
	envID := owner.project("shop").Environment.ID
	const secret = "a line of the code"
	big := "// " + strings.Repeat(secret+" ", 2000) + "\nexport default { fetch: () => new Response('ok') };\n"
	var made partsFn
	owner.ok("POST", "/v1/environments/"+envID+"/functions", map[string]any{"name": "hello", "runner": runner["f/fake"]}, &made)
	base := "/v1/functions/" + made.Function.ID
	spec := func(content string) map[string]any {
		return map[string]any{"entry": "index.js", "files": []map[string]any{{"path": "index.js", "content": content}, {"path": "data.bin", "content": "AAEC", "encoding": "base64"}}}
	}
	owner.ok("PUT", base, map[string]any{"spec": spec(big)}, nil)

	type file struct {
		Path, Encoding, Digest, Content string
		Bytes                           int64
	}
	type code struct {
		Spec struct {
			Entry string
			Files []file
		}
		FileList []file
		Version  int64
		Dirty    bool
		Client   string
	}
	type view struct {
		code
		Workcopy *code
	}
	ask := func(method, path string, body any, out any) int {
		t.Helper()
		res := owner.do(method, path, body, out)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d", method, path, res.StatusCode)
		}
		b := make([]byte, 1<<20)
		n, _ := res.Body.Read(b)
		if has, light := strings.Contains(string(b[:n]), secret), strings.HasSuffix(path, "code=false"); has == light {
			t.Errorf("%s %s has the code: %t", method, path, has)
		}
		return n
	}

	var whole, light view
	before, after := ask("GET", base, nil, &whole), ask("GET", base+"?code=false", nil, &light)
	if len(whole.Spec.Files) != 2 || whole.Spec.Files[0].Content != big || whole.FileList != nil || whole.Workcopy != nil {
		t.Errorf("the whole function changed: %+v", whole.FileList)
	}
	l := light.FileList
	if light.Spec.Files != nil || light.Spec.Entry != "index.js" || len(l) != 2 || l[0].Path != "index.js" || l[0].Bytes != int64(len(big)) || !strings.HasPrefix(l[0].Digest, "sha256:") ||
		l[1].Bytes != 3 || l[1].Encoding != "base64" || l[1].Digest != "sha256:ae4b3280e56e2faf83f414a6e3dabe9d5fbe18976544c05fed121accb85b53fc" {
		t.Errorf("without code: %+v", l)
	}
	if light.Workcopy != nil {
		t.Error("a working copy nobody has")
	}

	// Unpublished changes come with the same answer: that there are some, which files, who saved them.
	var saved, wc, wcLight code
	ask("PUT", base+"/workcopy?code=false", map[string]any{"files": []map[string]any{{"path": "index.js", "content": big + "// edited"}}, "client": "vscode"}, &saved)
	wcBefore, wcAfter := ask("GET", base+"/workcopy", nil, &wc), ask("GET", base+"/workcopy?code=false", nil, &wcLight)
	if wc.Spec.Files[0].Content != big+"// edited" || wcLight.Spec.Files != nil || wcLight.FileList[0].Bytes != int64(len(big)+9) {
		t.Errorf("the working copy: %+v", wcLight)
	}
	light = view{}
	ask("GET", base+"?code=false", nil, &light)
	w := light.Workcopy
	if w == nil || !w.Dirty || w.Client != "vscode" || w.Version != saved.Version || w.FileList[0].Digest == light.FileList[0].Digest || w.FileList[1].Digest != light.FileList[1].Digest {
		t.Fatalf("with a working copy: %+v", w)
	}
	t.Logf("bytes for a function with %d of code: function %d, now %d; working copy %d, now %d", len(big), before, after, wcBefore, wcAfter)

	// Files that did not change go back as their digest: the code is not sent again, and what is saved is whole.
	byDigest := func(l []file) map[string]any {
		out := []map[string]any{}
		for _, f := range l {
			out = append(out, map[string]any{"path": f.Path, "content": "", "encoding": f.Encoding, "digest": f.Digest})
		}
		return map[string]any{"entry": "index.js", "files": out, "limits": map[string]any{"timeoutMs": 5000}}
	}
	var chk struct{ Errors []string }
	owner.ok("POST", base+"/check", map[string]any{"spec": byDigest(w.FileList)}, &chk)
	if len(chk.Errors) != 0 {
		t.Errorf("a check by digest: %v", chk.Errors)
	}
	gone := byDigest(w.FileList)
	gone["files"].([]map[string]any)[0]["digest"] = "sha256:00"
	if res := owner.do("PUT", base, map[string]any{"spec": gone}, nil); res.StatusCode != http.StatusConflict {
		t.Errorf("a digest nobody has: %d", res.StatusCode)
	}
	// In a working copy a file somebody else changed meanwhile stays theirs: the sender did not touch it.
	ask("PUT", base+"/workcopy?code=false", map[string]any{"spec": gone, "baseVersion": saved.Version}, nil)
	if ask("GET", base+"/workcopy", nil, &wc); wc.Spec.Files[0].Content != big+"// edited" {
		t.Error("the working copy lost the file it was only told about")
	}
	// And one that was deleted there stays deleted, while the sender's own change is saved.
	var two, less code
	ask("PUT", base+"/workcopy?code=false", map[string]any{"files": []map[string]any{{"path": "extra.js", "content": "1"}}}, &two)
	owner.ok("PUT", base+"/workcopy", map[string]any{"delete": []string{"extra.js"}, "baseVersion": two.Version}, nil)
	sent := byDigest(two.FileList)
	sent["limits"] = map[string]any{"timeoutMs": 7000}
	if ask("PUT", base+"/workcopy?code=false", map[string]any{"spec": sent, "baseVersion": two.Version}, &less); len(less.FileList) != 2 {
		t.Errorf("a file deleted elsewhere came back, or the save was lost: %+v", less.FileList)
	}
	var done struct{ Function view }
	ask("PUT", base+"?code=false", map[string]any{"spec": byDigest(w.FileList)}, &done)
	whole = view{}
	ask("GET", base, nil, &whole)
	if f := whole.Spec.Files; len(f) != 2 || f[0].Content != big+"// edited" || f[0].Digest != "" || f[1].Content != "AAEC" || f[1].Encoding != "base64" || done.Function.FileList[0].Digest != w.FileList[0].Digest {
		t.Errorf("saved by digest: %+v", done.Function.FileList)
	}

	ask("DELETE", base+"/workcopy?code=false", nil, nil)
	light = view{}
	if ask("GET", base+"?code=false", nil, &light); light.Workcopy != nil {
		t.Error("the working copy is still there after it was dropped")
	}
	// The canvas has none either.
	if res, raw := owner.raw("GET", "/v1/environments/"+envID+"/view", nil); res.StatusCode != 200 || strings.Contains(string(raw), secret) {
		t.Errorf("the environment has the code: %d", res.StatusCode)
	}
}

// The canvas and the history sheet ask without contents (D455): no text of a file, no code, and no values of what others have staged.
func TestViewsWithoutContents(t *testing.T) {
	h, runner := artifactHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	env := "/v1/environments/" + p.Environment.ID
	const secret = "a line of a file"
	big := strings.Repeat(secret+"\n", 2000)
	create := map[string]any{"op": "create", "input": map[string]any{"name": "web", "kind": "service", "source": map[string]string{"image": "nginx"}}}
	owner.ok("POST", env+"/changeset/changes", create, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	web := resourcesOf(owner, p.Environment.ID)["web"]
	write := func(c *client, text string) {
		t.Helper()
		c.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"files": []map[string]any{{"path": "/etc/app.conf", "content": text}}}}, nil)
	}
	write(owner, big)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	var made partsFn
	owner.ok("POST", env+"/functions", map[string]any{"name": "hello", "runner": runner["f/fake"]}, &made)
	owner.ok("PUT", "/v1/functions/"+made.Function.ID, map[string]any{"spec": map[string]any{"entry": "index.js", "files": []map[string]any{{"path": "index.js", "content": "// " + secret + "\nexport default {}"}}}}, nil)
	other, _ := h.member(owner, p, "other@example.com", domain.ProjectEditor)
	write(other, big+"changed")

	get := func(path string) string {
		t.Helper()
		res, raw := owner.raw("GET", path, nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", path, res.StatusCode, raw)
		}
		return string(raw)
	}
	// Your own staged edits are named, not carried: a function's code and a file.
	mine := "// " + secret + " staged"
	owner.ok("POST", "/v1/functions/"+made.Function.ID+"/stage", map[string]any{"spec": map[string]any{"entry": "index.js", "files": []map[string]any{{"path": "index.js", "content": mine}}}}, nil)
	write(owner, big+"mine")
	head, _ := strconv.Atoi(h.head(p.Environment.ID))
	for _, path := range []string{env + "/view", env + "/history/" + strconv.Itoa(head), env + "/history/" + strconv.Itoa(head-1)} {
		whole, light := get(path), get(path+"?contents=false")
		if !strings.Contains(whole, secret) {
			t.Errorf("%s lost its contents", path)
		}
		if strings.Contains(light, secret) {
			t.Errorf("%s?contents=false has contents", path)
		}
		if !strings.Contains(light, "/etc/app.conf") {
			t.Errorf("%s?contents=false does not name the file", path)
		}
		t.Logf("%s: %d bytes, without contents %d", strings.TrimPrefix(path, env), len(whole), len(light))
	}
	if whole := get(env + "/changeset"); !strings.Contains(whole, "staged") || strings.Contains(whole, `"partial"`) {
		t.Error("the changeset itself is not whole")
	}
	var v struct {
		Changeset struct{ Changes []struct{ Partial bool } }
		Resources []struct {
			Name  string
			Files []struct{ Digest, Content string }
		}
		OtherDrafts []struct {
			Author  struct{ Name string }
			Changes []struct{ Summary string }
		}
	}
	owner.ok("GET", env+"/view?contents=false", nil, &v)
	if len(v.OtherDrafts) != 1 || len(v.OtherDrafts[0].Changes) != 1 {
		t.Errorf("who has staged how much: %+v", v)
	}
	if len(v.Changeset.Changes) != 2 || !v.Changeset.Changes[0].Partial || !v.Changeset.Changes[1].Partial {
		t.Errorf("staged rows do not say that contents are missing: %+v", v.Changeset.Changes)
	}
	for _, r := range v.Resources {
		if r.Name == "web" && (len(r.Files) != 1 || r.Files[0].Content != "" || r.Files[0].Digest != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(big+"mine")))) {
			t.Errorf("the file is not named by its digest: %+v", r.Files)
		}
	}
}

func (h *harness) head(envID string) string {
	h.t.Helper()
	r, err := h.st.GetRevision(context.Background(), envID, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	return strconv.FormatInt(r.Number, 10)
}
