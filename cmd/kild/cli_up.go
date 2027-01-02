package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
)

// ---- ignore rules (gitignore syntax) ----

// alwaysIgnored never go into an upload.
var alwaysIgnored = map[string]bool{".git": true, "node_modules": true, linkDir: true}

type ignoreRule struct {
	base    string // directory the file is in, relative to the root ("" = root)
	re      *regexp.Regexp
	neg     bool
	dirOnly bool
}

type ignorer struct{ rules []ignoreRule }

// load adds the rules of dir's .gitignore and .kildignore (dir relative to root).
func (ig *ignorer) load(root, dir string) {
	for _, name := range []string{".gitignore", ".kildignore"} {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(dir), name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if r, ok := parseIgnore(dir, line); ok {
				ig.rules = append(ig.rules, r)
			}
		}
	}
}

// parseIgnore turns one gitignore line into a rule (git-scm.com/docs/gitignore).
func parseIgnore(base, line string) (ignoreRule, bool) {
	line = strings.TrimRight(line, "\r")
	if !strings.HasSuffix(line, `\ `) {
		line = strings.TrimRight(line, " ")
	}
	if line == "" || strings.HasPrefix(line, "#") {
		return ignoreRule{}, false
	}
	r := ignoreRule{base: base}
	if strings.HasPrefix(line, "!") {
		r.neg, line = true, line[1:]
	} else if strings.HasPrefix(line, `\`) {
		line = line[1:] // \# and \! are literal
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly, line = true, strings.TrimSuffix(line, "/")
	}
	anchored := strings.Contains(line, "/")
	line = strings.TrimPrefix(line, "/")
	var b strings.Builder
	b.WriteString("^")
	if !anchored {
		b.WriteString("(?:.*/)?") // a bare name matches at any depth
	}
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case strings.HasPrefix(line[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(line[i:], "/**") && i+3 == len(line):
			b.WriteString("/.*")
			i += 2
		case strings.HasPrefix(line[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '[':
			if j := strings.IndexByte(line[i:], ']'); j > 0 {
				cls := line[i+1 : i+j]
				if strings.HasPrefix(cls, "!") {
					cls = "^" + cls[1:]
				}
				b.WriteString("[" + strings.ReplaceAll(cls, `\`, `\\`) + "]")
				i += j
			} else {
				b.WriteString(`\[`)
			}
		case c == '\\' && i+1 < len(line):
			i++
			b.WriteString(regexp.QuoteMeta(string(line[i])))
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return ignoreRule{}, false
	}
	r.re = re
	return r, true
}

// ignored reports whether rel (slash-separated, relative to the root) is excluded.
// The last matching rule wins, as in git; deeper files' rules come later.
func (ig *ignorer) ignored(rel string, isDir bool) bool {
	if alwaysIgnored[path.Base(rel)] && isDir {
		return true
	}
	out := false
	for _, r := range ig.rules {
		sub := rel
		if r.base != "" {
			if !strings.HasPrefix(rel, r.base+"/") {
				continue
			}
			sub = rel[len(r.base)+1:]
		}
		if r.dirOnly && !isDir {
			continue
		}
		if r.re.MatchString(sub) {
			out = !r.neg
		}
	}
	return out
}

// ---- packing ----

type packed struct {
	file       *os.File // the .tar.gz, deleted by close
	files      int
	raw, gz    int64
	tops       map[string]int64 // raw bytes per top-level entry, for the size error
	tooLarge   bool
	limit      int64
	sourceRoot string
}

func (p *packed) close() {
	if p.file != nil {
		_ = p.file.Close()
		_ = os.Remove(p.file.Name())
	}
}

type countWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (c countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n.Add(int64(n))
	return n, err
}

// pack writes dir as a .tar.gz into a temp file, honouring the ignore rules.
// It stops early once the archive passes limit (tooLarge).
func pack(dir string, limit int64, progress func(files int, raw, gz int64)) (*packed, error) {
	f, err := os.CreateTemp("", "kild-up-*.tar.gz")
	if err != nil {
		return nil, &cliError{What: "Can't create a temporary file", Why: err.Error(), Fix: "Free some disk space, or point TMPDIR (TEMP on Windows) at a writable directory.", Code: "tmp"}
	}
	p := &packed{file: f, tops: map[string]int64{}, limit: limit, sourceRoot: dir}
	var gzN atomic.Int64
	gw := gzip.NewWriter(countWriter{f, &gzN})
	tw := tar.NewWriter(gw)
	ig := &ignorer{}
	ig.load(dir, "")
	errStop := fmt.Errorf("stop")
	walkErr := filepath.WalkDir(dir, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, abs)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if ig.ignored(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		if !mode.IsRegular() && !mode.IsDir() && mode&fs.ModeSymlink == 0 {
			return nil // sockets, devices, pipes
		}
		link := ""
		if mode&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(abs); err != nil {
				return err
			}
		}
		h, err := tar.FileInfoHeader(info, filepath.ToSlash(link))
		if err != nil {
			return err
		}
		h.Name, h.Uid, h.Gid, h.Uname, h.Gname = rel, 0, 0, "", ""
		if d.IsDir() {
			h.Name += "/"
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if d.IsDir() {
			ig.load(dir, rel)
			return nil
		}
		if mode.IsRegular() {
			src, err := os.Open(abs)
			if err != nil {
				return err
			}
			n, err := io.Copy(tw, src)
			_ = src.Close()
			if err != nil {
				return err
			}
			p.files++
			p.raw += n
			top, _, _ := strings.Cut(rel, "/")
			p.tops[top] += n
		}
		if progress != nil {
			progress(p.files, p.raw, gzN.Load())
		}
		if limit > 0 && gzN.Load() > limit {
			p.tooLarge = true
			return errStop
		}
		return nil
	})
	if walkErr != nil && walkErr != errStop {
		p.close()
		return nil, &cliError{What: "Can't pack " + dir, Why: walkErr.Error(), Fix: "Fix the file's permissions, or add it to .kildignore.", Code: "pack_failed"}
	}
	if err := tw.Close(); err != nil {
		p.close()
		return nil, err
	}
	if err := gw.Close(); err != nil {
		p.close()
		return nil, err
	}
	p.gz = gzN.Load()
	return p, nil
}

// largest is the biggest top-level entry, as an ignore line.
func (p *packed) largest() string {
	name, n := "dist", int64(-1)
	for k, v := range p.tops {
		if v > n {
			name, n = k, v
		}
	}
	if st, err := os.Stat(filepath.Join(p.sourceRoot, name)); err == nil && st.IsDir() {
		return "/" + name + "/"
	}
	return "/" + name
}

// biggest lists the largest top-level entries, for the size error.
func (p *packed) biggest(n int) string {
	type kv struct {
		k string
		v int64
	}
	var all []kv
	for k, v := range p.tops {
		all = append(all, kv{k, v})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].v > all[j].v })
	var parts []string
	for i := 0; i < len(all) && i < n; i++ {
		parts = append(parts, fmt.Sprintf("%s (%s)", all[i].k, humanize.Bytes(uint64(all[i].v))))
	}
	return strings.Join(parts, ", ")
}

// ---- up / redeploy ----

const uploadPath = "/v1/resources/%s/upload" // served by the core for a g/upload source

func init() {
	var maxSize, message string
	var detach, dryRun, isStatic bool
	var poll time.Duration
	var so staticOpts
	up := &cobra.Command{
		Use:   "up [path]",
		Short: "Deploy this directory to the linked service",
		Long: `Packs the directory (the linked one, or the path given) into a .tar.gz and uploads
it to the linked service, which builds and deploys it; then follows the deployment
until it is live or fails.

Left out: .git, node_modules, .kild, and whatever .gitignore and .kildignore files
(gitignore syntax, at any depth) exclude. Uploads over --max-size are refused.

For a static site (picked by itself when the service is one, or with --static),
the directory is the site's files: kild up hashes them, sends only the files the
server does not have yet, and the new version goes live with one atomic switch.
An interrupted upload resumes when you run the same command again.`,
		Example: `  kild up
  kild up ./web --service web
  kild up -m "Fix the checkout total"
  kild up --dry-run            # pack only: show what would be sent
  kild up --detach             # don't wait for the deployment
  kild up --max-size 500MB
  kild up ./dist --static      # deploy built files to a static site`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			limit, err := humanize.ParseBytes(maxSize)
			if err != nil {
				return &cliError{What: "Can't read --max-size " + maxSize, Why: err.Error(), Fix: "Use a size like 100MB or 1GB.", Code: "usage"}
			}
			return runUp(cmd, firstArg(args), int64(limit), message, detach, dryRun, poll, isStatic, so)
		},
	}
	f := up.Flags()
	f.StringVar(&maxSize, "max-size", "100MB", "largest compressed upload; env KILD_MAX_SIZE")
	f.StringVarP(&message, "message", "m", "", `deployment title (default "kild up by <you>")`)
	f.BoolVar(&detach, "detach", false, "return once uploaded, without following the deployment")
	f.BoolVar(&dryRun, "dry-run", false, "pack and report the size, upload nothing")
	f.DurationVar(&poll, "poll-interval", time.Second, "how often to check the deployment's state; env KILD_POLL_INTERVAL")
	f.String("service", "", "service name or id (default: the linked one)")
	f.BoolVar(&isStatic, "static", false, "send the folder's files to a static site (default when the service is one)")
	f.IntVar(&so.parallel, "parallel", 6, "static sites: files sent at once; env KILD_PARALLEL")
	f.IntVar(&so.retries, "retries", 4, "static sites: tries again per file after a network or server error; env KILD_RETRIES")
	_ = up.RegisterFlagCompletionFunc("service", completeServices)
	root.AddCommand(cli(clientFlags(up)))

	var noCache, clearCache bool
	var buildOn string
	redeploy := &cobra.Command{
		Use:               "redeploy [service]",
		Short:             "Deploy the service's current revision again and follow it",
		Example:           "  kild redeploy\n  kild redeploy api --detach\n  kild redeploy api --no-cache\n  kild redeploy api --build-on forge --clear-cache",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, firstArg(args))
			if err != nil {
				return err
			}
			q := url.Values{}
			if noCache {
				q.Set("noCache", "true")
			}
			if clearCache {
				q.Set("clearCache", "true")
			}
			if buildOn != "" {
				q.Set("buildOn", buildOn)
			}
			if flagYes {
				q.Set("confirm", "true")
			}
			var d apiDeployment
			send := func() error {
				return s.c.do(cmd.Context(), http.MethodPost, "/v1/resources/"+url.PathEscape(s.id)+"/redeploy", q, nil, &d)
			}
			if err := send(); err != nil {
				if err := askServer(err, "Build on "+buildOn+"?", "Build there", "kild redeploy "+quoteArg(s.id)+" --build-on "+quoteArg(buildOn)+map[bool]string{true: " --no-cache"}[noCache]+map[bool]string{true: " --clear-cache"}[clearCache]); err != nil {
					return err
				}
				q.Set("confirm", "true")
				if err := send(); err != nil {
					return err
				}
			}
			if detach {
				return deployed(d)
			}
			return follow(cmd.Context(), s, d, poll)
		},
	}
	redeploy.Flags().BoolVar(&noCache, "no-cache", false, "build without what is in the build cache; other services keep theirs")
	redeploy.Flags().StringVar(&buildOn, "build-on", "", "build on this machine, whatever the build list says: a node's name, or server (kild builds machines <service> lists them)")
	redeploy.Flags().BoolVar(&clearCache, "clear-cache", false, "after the build, its machine deletes what only this service has in the build cache there")
	redeploy.Flags().BoolVar(&detach, "detach", false, "don't follow the deployment")
	redeploy.Flags().DurationVar(&poll, "poll-interval", time.Second, "how often to check the deployment's state; env KILD_POLL_INTERVAL")
	root.AddCommand(cli(clientFlags(redeploy)))
}

func deployed(d apiDeployment) error {
	if flagJSON {
		return printJSON(d)
	}
	stderr.step("deploy", stateGlyph(d.State), "Started "+d.ID+stderr.paint(rDim, stderr.dot()+d.State))
	stderr.step("", gNone, stderr.paint(rAccent, "kild logs -f --deployment "+d.ID))
	return nil
}

func runUp(cmd *cobra.Command, dir string, limit int64, message string, detach, dryRun bool, poll time.Duration, isStatic bool, so staticOpts) error {
	ctx := cmd.Context()
	svcFlag, _ := cmd.Flags().GetString("service")
	var s *service
	if !dryRun {
		var err error
		if s, err = resolveService(cmd, svcFlag); err != nil {
			return err
		}
	}
	if dir == "" {
		dir = "."
		if l, _ := findLink("."); l != nil {
			dir = l.dir
		}
	}
	dir, _ = filepath.Abs(dir)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return &cliError{What: "Can't deploy " + dir, Why: "It is not a directory.", Fix: "Pass the directory to deploy:", Cmd: "kild up ./path/to/app", Code: "usage"}
	}
	if isStatic || (s != nil && isStaticSite(ctx, s)) {
		return runUpStatic(cmd, s, dir, message, detach, dryRun, poll, so)
	}
	if !flagJSON {
		title := "Deploy " + filepath.Base(dir)
		if s != nil {
			title += " to " + s.name
		}
		stderr.brand(title)
	}
	sp := stderr.spin("pack", "Packing "+dir+"…")
	p, err := pack(dir, limit, func(files int, raw, gz int64) {
		sp.set(fmt.Sprintf("Packing%s%d files%s%s", stderr.dot(), files, stderr.dot(), humanize.Bytes(uint64(gz))))
	})
	if err != nil {
		sp.end(gFail, "")
		return err
	}
	defer p.close()
	if p.tooLarge {
		sp.end(gFail, "")
		return &cliError{What: "This directory is too large to upload", Why: fmt.Sprintf("The archive passed %s (--max-size) after %d files. Largest: %s.", humanize.Bytes(uint64(limit)), p.files, p.biggest(4)),
			Fix: "Leave build outputs and data out with a .kildignore file (gitignore syntax), or raise the limit:", Cmd: "echo " + p.largest() + " >> .kildignore\nkild up --max-size 500MB", Code: "too_large"}
	}
	if p.files == 0 {
		sp.end(gFail, "")
		return &cliError{What: "Nothing to upload", Why: "Every file in " + dir + " is ignored (.gitignore, .kildignore, .git, node_modules).", Fix: "Check the ignore files, or deploy another directory.", Code: "empty"}
	}
	sp.end(gOK, fmt.Sprintf("Packed %s%s%s%s", plural(p.files, "file"), stderr.dot(), humanize.Bytes(uint64(p.gz)), stderr.paint(rDim, " ("+humanize.Bytes(uint64(p.raw))+" before compression)")))
	if dryRun {
		if flagJSON {
			return printJSON(map[string]any{"dir": dir, "files": p.files, "bytes": p.raw, "compressedBytes": p.gz})
		}
		stderr.step("", gInfo, "Dry run: nothing was uploaded.")
		return nil
	}
	d, err := upload(ctx, s, p, message)
	if err != nil {
		return err
	}
	if detach {
		return deployed(d)
	}
	return follow(ctx, s, d, poll)
}

type progressReader struct {
	r io.Reader
	n *atomic.Int64
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.n.Add(int64(n))
	return n, err
}

// upload sends the archive and returns the deployment it started.
func upload(ctx context.Context, s *service, p *packed, message string) (apiDeployment, error) {
	var d apiDeployment
	if _, err := p.file.Seek(0, io.SeekStart); err != nil {
		return d, err
	}
	var sent atomic.Int64
	sp := stderr.spin("upload", "Uploading…")
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(150 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				n := sent.Load()
				sp.set(fmt.Sprintf("Uploading %d%%%s%s of %s", n*100/max(p.gz, 1), stderr.dot(), humanize.Bytes(uint64(n)), humanize.Bytes(uint64(p.gz))))
			}
		}
	}()
	req, err := s.c.newRequest(ctx, http.MethodPost, fmt.Sprintf(uploadPath, url.PathEscape(s.id)), nil, progressReader{p.file, &sent})
	if err != nil {
		close(done)
		return d, err
	}
	req.ContentLength = p.gz
	req.Header.Set("Content-Type", "application/gzip")
	if message != "" {
		req.Header.Set("X-Kild-Message", message)
	}
	res, err := s.c.hc.Do(req)
	close(done)
	if err != nil {
		sp.end(gFail, "")
		return d, s.c.transportErr(err)
	}
	defer func() { _ = res.Body.Close() }()
	ct := res.Header.Get("Content-Type")
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed || (res.StatusCode < 300 && !strings.Contains(ct, "json")) {
		sp.end(gFail, "")
		return d, &cliError{What: "This server doesn't accept uploads yet",
			Why: fmt.Sprintf("kild up sends the directory to POST %s, which needs the g/upload source component; %s answered %s.", fmt.Sprintf(uploadPath, "{id}"), s.c.base.Host, res.Status),
			Fix: "Update Kild on the server once it ships uploads, or deploy from Git: connect a repository to the service in the dashboard.", Code: "uploads_unsupported"}
	}
	if res.StatusCode >= 400 {
		sp.end(gFail, "")
		return d, s.c.problemErr(res)
	}
	if err := decodeJSON(res.Body, &d); err != nil {
		sp.end(gFail, "")
		return d, err
	}
	sp.end(gOK, "Uploaded "+humanize.Bytes(uint64(p.gz)))
	return d, nil
}

// follow polls the deployment until it settles, one step line per state.
func follow(ctx context.Context, s *service, d apiDeployment, poll time.Duration) error {
	start := time.Now()
	last := ""
	var sp *spinner
	show := func(dep apiDeployment) {
		if dep.State == last || flagJSON {
			return
		}
		if sp != nil {
			sp.end(gOK, upperFirst(last))
		}
		last = dep.State
		sp = nil
		if !terminal(dep.State) {
			sp = stderr.spin("deploy", upperFirst(dep.State)+"…")
		}
	}
	show(d)
	for !terminal(d.State) {
		select {
		case <-ctx.Done():
			if sp != nil {
				sp.end(gInfo, "Stopped following; the deployment continues on the server: kild status")
			}
			return nil
		case <-time.After(poll):
		}
		var next struct {
			Deployment apiDeployment `json:"deployment"`
		}
		if err := s.c.do(ctx, http.MethodGet, "/v1/deployments/"+url.PathEscape(d.ID), nil, nil, &next); err != nil {
			if sp != nil {
				sp.end(gFail, "")
			}
			return err
		}
		d = next.Deployment
		if sp != nil {
			sp.set(fmt.Sprintf("%s…%s%s", upperFirst(d.State), stderr.dot(), time.Since(start).Round(time.Second)))
		}
		show(d)
	}
	if flagJSON {
		return printJSON(d)
	}
	switch d.State {
	case "active", "sleeping":
		if state, g := shownState(d.State, d.Message); g != gOK {
			stderr.step("deploy", g, "Deployed, "+state+stderr.paint(rDim, stderr.dot()+time.Since(start).Round(time.Second).String()+stderr.dot()+d.ID))
			_, why, _ := strings.Cut(d.Message, ": ")
			stderr.note("", upperFirst(strings.TrimSuffix(why, "."))+". Follow its logs: kild logs -f --deployment "+d.ID)
			return nil
		}
		stderr.step("deploy", gOK, "Live"+stderr.paint(rDim, stderr.dot()+time.Since(start).Round(time.Second).String()+stderr.dot()+d.ID))
		return nil
	case "paused":
		stderr.step("deploy", gWarn, "Built but not started: "+s.name+" is paused. Start it with: kild resume "+s.name)
		return nil
	case "failed", "crashed":
		var lines []logLine
		q := url.Values{"deploymentId": {d.ID}, "limit": {"15"}}
		if s.c.do(ctx, http.MethodGet, "/v1/resources/"+url.PathEscape(s.id)+"/logs", q, nil, &lines) == nil && len(lines) > 0 {
			stderr.step("logs", gInfo, "Last lines:")
			p := &logPrinter{t: stderr}
			for i := range lines {
				p.print(&lines[i])
			}
		}
		return &cliError{What: "The deployment " + d.State, Why: firstNonEmpty(d.Message, "No reason was given."), Fix: "Read its full logs:", Cmd: "kild logs --deployment " + d.ID, Code: "deploy_" + d.State}
	}
	stderr.step("deploy", stateGlyph(d.State), upperFirst(d.State)+stderr.paint(rDim, stderr.dot()+firstNonEmpty(d.Message, d.ID)))
	return nil
}
