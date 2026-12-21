package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
)

// kild up for a static site (D208, D257): hash every file, offer the list,
// send only the files the server lacks, then commit. The protocol follows
// Netlify's file-digest deploys and Cloudflare Pages' check-missing: an
// interrupted upload resumes, and a rerun sends nothing the site already has.

type staticEntry struct {
	Path string `json:"path"`
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

type staticUpload struct {
	Deploy       string    `json:"deploy"`
	Missing      []string  `json:"missing"`
	MissingBytes int64     `json:"missingBytes"`
	Files        int       `json:"files"`
	Bytes        int64     `json:"bytes"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

type staticWarning struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// staticOpts are kild up's static flags.
type staticOpts struct {
	parallel, retries int
}

// scanStatic lists dir's files (ignore rules apply) with their SHA-256, in path order.
func scanStatic(dir string, workers int, progress func(files int, bytes int64)) ([]staticEntry, map[string]string, error) {
	type job struct{ abs, rel string }
	var jobs []job
	ig := &ignorer{}
	ig.load(dir, "")
	err := filepath.WalkDir(dir, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, abs)
		rel = filepath.ToSlash(rel) // Windows paths go up with forward slashes
		if rel == "." {
			return nil
		}
		if ig.ignored(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			ig.load(dir, rel)
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			st, err := os.Stat(abs) // a link to a file uploads the file; links to folders are skipped
			if err != nil || !st.Mode().IsRegular() {
				return nil
			}
		} else if !d.Type().IsRegular() {
			return nil
		}
		jobs = append(jobs, job{abs, rel})
		return nil
	})
	if err != nil {
		return nil, nil, &cliError{What: "Can't read " + dir, Why: err.Error(), Fix: "Fix the file's permissions, or add it to .kildignore.", Code: "scan_failed"}
	}
	out := make([]staticEntry, len(jobs))
	paths := make(map[string]string, len(jobs)) // hash -> a local file with it
	var mu sync.Mutex
	var done atomic.Int64
	var bytes atomic.Int64
	var firstErr error
	var wg sync.WaitGroup
	next := atomic.Int64{}
	for range max(workers, 1) {
		wg.Go(func() {
			for {
				i := int(next.Add(1) - 1)
				if i >= len(jobs) {
					return
				}
				h, n, err := hashFile(jobs[i].abs)
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = &cliError{What: "Can't read " + jobs[i].rel, Why: err.Error(), Fix: "Fix the file's permissions, or add it to .kildignore.", Code: "scan_failed"}
				}
				out[i] = staticEntry{Path: jobs[i].rel, Hash: h, Size: n}
				paths[h] = jobs[i].abs
				mu.Unlock()
				bytes.Add(n)
				if progress != nil {
					progress(int(done.Add(1)), bytes.Load())
				}
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return nil, nil, firstErr
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, paths, nil
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// listDigest names a file list, so a rerun of the same files resumes its upload.
func listDigest(es []staticEntry) string {
	h := sha256.New()
	for _, e := range es {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\n", e.Path, e.Hash, e.Size)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// resumeFile remembers the last unfinished upload of a site on this machine.
func resumeFile(siteID string) string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "kild", "static-uploads", siteID+".json")
}

type resumeState struct {
	Deploy string `json:"deploy"`
	Digest string `json:"digest"`
}

func readResume(siteID, digest string) string {
	var r resumeState
	if p := resumeFile(siteID); p != "" {
		if raw, err := os.ReadFile(p); err == nil && json.Unmarshal(raw, &r) == nil && r.Digest == digest {
			return r.Deploy
		}
	}
	return ""
}

func writeResume(siteID string, r *resumeState) {
	p := resumeFile(siteID)
	if p == "" {
		return
	}
	if r == nil {
		_ = os.Remove(p)
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	raw, _ := json.Marshal(r)
	_ = os.WriteFile(p, raw, 0o600)
}

// isStaticSite asks the server whether s is a static site.
func isStaticSite(ctx context.Context, s *service) bool {
	var v struct {
		ID string `json:"id"`
	}
	return s.c.do(ctx, http.MethodGet, "/v1/static/"+url.PathEscape(s.id), nil, nil, &v) == nil
}

func runUpStatic(cmd *cobra.Command, s *service, dir, message string, detach, dryRun bool, poll time.Duration, o staticOpts) error {
	ctx := cmd.Context()
	if !flagJSON {
		title := "Deploy " + filepath.Base(dir)
		if s != nil {
			title += " to " + s.name
		}
		stderr.brand(title + stderr.paint(rDim, stderr.dot()+"static site"))
	}
	sp := stderr.spin("scan", "Hashing "+dir+"…")
	entries, local, err := scanStatic(dir, runtime.NumCPU(), func(files int, bytes int64) {
		sp.set(fmt.Sprintf("Hashing%s%s%s%s", stderr.dot(), plural(files, "file"), stderr.dot(), humanize.Bytes(uint64(bytes))))
	})
	if err != nil {
		sp.end(gFail, "")
		return err
	}
	var total int64
	for _, e := range entries {
		total += e.Size
	}
	if len(entries) == 0 {
		sp.end(gFail, "")
		return &cliError{What: "Nothing to upload", Why: "Every file in " + dir + " is ignored (.gitignore, .kildignore, .git, node_modules), or the folder is empty.",
			Fix: "Point kild up at the build's output folder, after building:", Cmd: "npm run build\nkild up ./dist --static", Code: "empty"}
	}
	sp.end(gOK, fmt.Sprintf("Hashed %s%s%s", plural(len(entries), "file"), stderr.dot(), humanize.Bytes(uint64(total))))
	if dryRun {
		if flagJSON {
			return printJSON(map[string]any{"dir": dir, "files": len(entries), "bytes": total})
		}
		stderr.step("", gInfo, "Dry run: nothing was uploaded.")
		return nil
	}
	base := "/v1/static/" + url.PathEscape(s.id) + "/deploys"
	digest := listDigest(entries)
	var u staticUpload
	if id := readResume(s.id, digest); id != "" && s.c.do(ctx, http.MethodGet, base+"/"+url.PathEscape(id), nil, nil, &u) == nil {
		stderr.step("upload", gInfo, "Resuming upload "+u.Deploy)
	} else if err := s.c.do(ctx, http.MethodPost, base, nil, map[string]any{"files": entries, "message": message}, &u); err != nil {
		return err
	}
	writeResume(s.id, &resumeState{Deploy: u.Deploy, Digest: digest})
	if err := sendBlobs(ctx, s, u, local, o); err != nil {
		return err
	}
	var out struct {
		Deployment apiDeployment   `json:"deployment"`
		Warnings   []staticWarning `json:"warnings"`
		PreviewURL string          `json:"previewUrl"`
	}
	if err := s.c.do(ctx, http.MethodPost, base+"/"+url.PathEscape(u.Deploy)+"/commit", nil, nil, &out); err != nil {
		return err
	}
	writeResume(s.id, nil)
	for _, w := range out.Warnings {
		stderr.step("", gWarn, w.Text)
	}
	if out.PreviewURL != "" && !flagJSON {
		stderr.step("preview", gInfo, "This deployment's own address: "+stderr.paint(rAccent, out.PreviewURL)+stderr.paint(rDim, stderr.dot()+"answers now, also before it goes live"))
	}
	if detach {
		return deployed(out.Deployment)
	}
	return follow(ctx, s, out.Deployment, poll)
}

// sendBlobs PUTs the missing files, o.parallel at a time, retrying server and
// network errors with a doubling backoff.
func sendBlobs(ctx context.Context, s *service, u staticUpload, local map[string]string, o staticOpts) error {
	if len(u.Missing) == 0 {
		stderr.step("upload", gOK, fmt.Sprintf("Nothing to send: the server has all %s", plural(u.Files, "file")))
		return nil
	}
	var sent atomic.Int64
	sp := stderr.spin("upload", "Uploading…")
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(150 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				n := sent.Load()
				sp.set(fmt.Sprintf("Uploading %d%%%s%s of %s", n*100/max(u.MissingBytes, 1), stderr.dot(), humanize.Bytes(uint64(n)), humanize.Bytes(uint64(u.MissingBytes))))
			}
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var once sync.Once
	var firstErr error
	var wg sync.WaitGroup
	work := make(chan string)
	for range max(o.parallel, 1) {
		wg.Go(func() {
			for h := range work {
				if err := putBlobRetry(ctx, s, u.Deploy, h, local[h], &sent, o.retries); err != nil {
					once.Do(func() { firstErr = err; cancel() })
				}
			}
		})
	}
	for _, h := range u.Missing {
		select {
		case work <- h:
		case <-ctx.Done():
		}
	}
	close(work)
	wg.Wait()
	close(stop)
	if firstErr != nil {
		sp.end(gFail, "")
		return firstErr
	}
	sp.end(gOK, fmt.Sprintf("Uploaded %s%s%s%s", plural(len(u.Missing), "file"), stderr.dot(), humanize.Bytes(uint64(u.MissingBytes)),
		stderr.paint(rDim, fmt.Sprintf(" (%s already on the server)", plural(u.Files-len(u.Missing), "file")))))
	return nil
}

func putBlobRetry(ctx context.Context, s *service, deploy, hash, file string, sent *atomic.Int64, retries int) error {
	wait := 500 * time.Millisecond
	for try := 0; ; try++ {
		n, retry, err := putBlob(ctx, s, deploy, hash, file, sent)
		if err == nil {
			return nil
		}
		sent.Add(-n)
		if !retry || try >= retries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
	}
}

// putBlob sends one file; retry says whether trying again may help.
func putBlob(ctx context.Context, s *service, deploy, hash, file string, sent *atomic.Int64) (int64, bool, error) {
	if file == "" {
		return 0, false, &cliError{What: "The server asked for a file this upload doesn't have", Why: "Hash " + hash + " is not one of the files hashed here.", Fix: "Run kild up again.", Code: "bad_response"}
	}
	f, err := os.Open(file)
	if err != nil {
		return 0, false, &cliError{What: "Can't read " + file, Why: err.Error(), Fix: "Check that nothing changed or removed the file mid-upload, then run kild up again: it resumes.", Code: "read_failed"}
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return 0, false, err
	}
	var n atomic.Int64
	body := progressReader{f, &n}
	req, err := s.c.newRequest(ctx, http.MethodPut, "/v1/static/blobs/"+hash, url.Values{"deploy": {deploy}}, body)
	if err != nil {
		return 0, false, err
	}
	req.ContentLength = st.Size()
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := s.c.hc.Do(req)
	sent.Add(n.Load())
	if err != nil {
		return n.Load(), ctx.Err() == nil, s.c.transportErr(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 400 {
		retry := res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests
		perr := s.c.problemErr(res)
		if res.StatusCode == http.StatusUnprocessableEntity || strings.Contains(perr.Error(), "mismatch") {
			perr = &cliError{What: "A file changed while it was uploading", Why: file + " no longer matches the hash kild up read.", Fix: "Stop whatever writes to the folder (a dev server, a watcher), then run kild up again.", Code: "changed"}
		}
		return n.Load(), retry, perr
	}
	_, _ = io.Copy(io.Discard, res.Body)
	return n.Load(), false, nil
}

// kild static deployments: a site's deployments with their preview addresses (D308).
func init() {
	c := &cobra.Command{Use: "static", Short: "Static sites: deployments and their preview addresses"}
	ls := &cobra.Command{Use: "deployments [site]", Aliases: []string{"previews", "ls"}, Short: "List a static site's deployments, which is live, and each one's preview URL", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) > 0 {
				arg = args[0]
			}
			r, err := resolveEnvResource(cmd, "static", arg)
			if err != nil {
				return err
			}
			var v struct {
				Deployments []struct {
					DeploymentID string    `json:"deploymentId"`
					State        string    `json:"state"`
					Title        string    `json:"title"`
					CreatedAt    time.Time `json:"createdAt"`
					Live         bool      `json:"live"`
					PreviewURL   string    `json:"previewUrl"`
				} `json:"deployments"`
				PreviewsOff string `json:"previewsOff"`
			}
			if err := r.c.do(cmd.Context(), http.MethodGet, "/v1/static/"+url.PathEscape(r.id), nil, nil, &v); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(v.Deployments)
			}
			if len(v.Deployments) == 0 {
				stdout.step("static", gInfo, r.name+" has no deployments yet. Deploy it: kild up ./dist --static")
				return nil
			}
			rows := make([][]string, 0, len(v.Deployments))
			for _, d := range v.Deployments {
				state := d.State
				if d.Live {
					state = "live"
				}
				rows = append(rows, []string{d.DeploymentID, state, ago(d.CreatedAt), cmp.Or(d.PreviewURL, "-"), d.Title})
			}
			table(stdout, []string{"DEPLOYMENT", "STATE", "CREATED", "PREVIEW", "TITLE"}, rows)
			if v.PreviewsOff != "" {
				stdout.step("", gInfo, v.PreviewsOff)
			}
			return nil
		}}
	c.AddCommand(ls)
	root.AddCommand(cli(clientFlags(c)))
}
