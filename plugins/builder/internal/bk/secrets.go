package bk

// Cache credentials and daemon settings. A cache ref's secret_attrs never go
// on buildctl's command line (ps shows every argument to every user):
//   - registry caches: a per-build docker config (0700 dir, 0600 file) that
//     buildctl's session hands to BuildKit, removed with the build's scratch dir
//     (or at the next start, when Kild is killed during the build);
//   - s3 caches: BuildKit's s3 backend reads AWS credentials in the daemon,
//     not in buildctl (moby/buildkit cache/remotecache/s3), so the daemon Kild
//     starts reads AWS_SHARED_CREDENTIALS_FILE, written 0600 for the builds
//     that need it and removed after them. The SDK loads it for every import
//     and export, so changing keys needs no restart; builds needing other keys
//     wait for the file.
// A ref whose secrets cannot be delivered is skipped with a warning.
// The daemon's settings (mirrors: BuildKit reads them only at start) are a
// spec; a different spec restarts the daemon, but only while no build runs.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/layers"
	"github.com/lu2000luk/kild/core/registry"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

// specVersion changes when what Kild starts the daemon with changes (v2: the
// AWS credentials file, v3: no devices), so daemons started by an older Kild
// restart once.
const specVersion = "v3"

// daemonSpec is the buildkitd.toml for this config, with gc (gcTOML) at its
// end, and the spec it hashes to.
func (c *Config) daemonSpec(gc string) (toml, spec string) {
	own := slices.ContainsFunc(c.DaemonExtraArgs, ownConfig)
	if c.Mirrors && !own {
		file := map[string]any{"registry.mirror.prefix": c.MirrorPrefix}
		if len(c.MirrorUpstreams) > 0 {
			ups := make([]any, 0, len(c.MirrorUpstreams))
			for _, u := range c.MirrorUpstreams {
				ups = append(ups, map[string]any{"name": u, "url": "https://" + u, "enabled": true})
			}
			file["registry.mirror.upstreams"] = ups
		}
		toml = registry.BuildkitTOML(config.NewResolver(nil, file), c.Registry, c.RegistryInsecure)
	}
	if !own {
		toml += gc
	}
	sum := sha256.Sum256([]byte(toml))
	return toml, specVersion + ":" + hex.EncodeToString(sum[:])
}

var inflightSeq atomic.Int64

// inflight marks a build running on this host's daemon until the returned func
// is called. Without a build it only keeps the daemon from being restarted.
func inflight(work string, build *layers.Build) func() {
	dir := filepath.Join(work, "inflight")
	_ = os.MkdirAll(dir, 0o750)
	p := filepath.Join(dir, markOf(os.Getpid())+strconv.FormatInt(inflightSeq.Add(1), 10))
	var body []byte
	if build != nil {
		body, _ = json.Marshal(build)
	}
	if err := os.WriteFile(p, body, 0o640); err != nil {
		return func() {} // shortcut: unmarked, a settings change may restart the daemon under this build; only on a full disk
	}
	return func() { _ = os.Remove(p) }
}

// markOf begins the names of a process's marks. Its id alone is not enough: on a
// build machine, and in a container, ids begin anew, so the builder after one that
// was killed has the same id and would take the killed build for one of its own.
func markOf(pid int) string {
	began, _ := processStart(pid)
	return strconv.Itoa(pid) + "-" + began + "-"
}

// marks are the files of inflight whose process runs, or has ended: update
// takes those in, and removes them.
func marks(work string, runs bool) (out []string) {
	dir := filepath.Join(work, "inflight")
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		pid, _ := strconv.Atoi(strings.SplitN(e.Name(), "-", 2)[0])
		_, alive := processStart(pid)
		if (alive && strings.HasPrefix(e.Name(), markOf(pid))) == runs {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// idle reports whether no build runs on the daemon.
func idle(work string) bool { return len(marks(work, true)) == 0 }

// awsProfile is the profile the daemon's AWS SDK reads (it inherits Kild's environment).
func awsProfile() string {
	if p := os.Getenv("AWS_PROFILE"); p != "" {
		return p
	}
	return "default"
}

// cacheSecrets prepares the build's registry logins and its cache refs: refs
// whose secrets can be delivered keep them off the command line, the others are dropped. env is
// added to buildctl's environment; release must run after the build.
func cacheSecrets(ctx context.Context, t Tools, s Solve, warn func(string)) (out *buildcachev1.CacheDescriptors, env []string, release func(), err error) {
	cd, dir := s.Cache, cmp.Or(s.LoginDir, filepath.Join(s.Dir, "docker"))
	release = func() {}
	auths := map[string]any{}
	for _, l := range s.Logins {
		auths[l.GetServer()] = dockerAuth(l.GetUsername(), l.GetPassword())
	}
	pushHost, _, _, _ := SplitRef(s.ImageRef)
	login := func() error {
		if len(auths) == 0 || t.Isolated && !t.CacheKeys {
			return nil
		}
		dc, err := writeDockerConfig(dir, auths, pushHost)
		if err == nil {
			env = append(env, "DOCKER_CONFIG="+dc)
		}
		return err
	}
	untrusted := t.Isolated && !t.CacheKeys
	if untrusted { // whoever takes over that BuildKit can ask buildctl for every login it finds
		dc, err := writeNoLogins(dir)
		if err != nil {
			return nil, nil, release, err
		}
		env = append(env, "DOCKER_CONFIG="+dc, "DOCKER_AUTH_CONFIG=")
	}
	if cd == nil || cd.Disabled {
		err := login()
		return cd, env, release, err
	}
	out = &buildcachev1.CacheDescriptors{MountNamespace: cd.MountNamespace, OwnKey: cd.OwnKey, Fresh: cd.Fresh}
	var s3Key map[string]string
	keep := func(r *buildcachev1.CacheRef) bool {
		sec := r.GetSecretAttrs()
		if len(sec) == 0 {
			return true
		}
		if untrusted {
			warn("skipping the " + r.GetType() + " build cache: it needs keys, and they do not go into a microVM that builds code from a fork")
			return false
		}
		switch r.GetType() {
		case "registry":
			host, _, _, err := SplitRef(r.Attrs["ref"])
			if err != nil || sec["username"] == "" {
				warn(fmt.Sprintf("skipping a registry cache: it has a login but no usable ref (%q)", r.Attrs["ref"]))
				return false
			}
			auths[host] = dockerAuth(sec["username"], sec["password"])
			if host == pushHost {
				pushHost = "" // a cache is written with its login: it may push
			}
			return true
		case "s3":
			switch {
			case s3Key != nil && !mapsEqual(s3Key, sec):
				warn("skipping an S3 cache ref with other keys than the build's first one: one build uses one S3 credential set")
				return false
			case t.Isolated: // the core gave the VM the keys
			case t.AWSCreds == "" && t.Note != "":
				warn("skipping the S3 build cache this time: " + t.Note + ". Its keys only reach BuildKit through the credentials file the restarted daemon reads")
				return false
			case t.AWSCreds == "":
				warn("skipping the S3 build cache: the BuildKit daemon at " + t.Addr + " (buildkitAddress) was not started by Kild, so the cache's keys cannot reach it without a command line. " +
					"Set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY in that daemon's environment and clear the keys in the bc/s3 instance, or clear buildkitAddress")
				return false
			}
			s3Key = sec
			return true
		}
		warn(fmt.Sprintf("skipping a %s cache: Kild cannot hand its credentials to BuildKit without a command line", r.GetType()))
		return false
	}
	for _, r := range cd.Imports {
		if keep(r) {
			out.Imports = append(out.Imports, r)
		}
	}
	for _, r := range cd.Exports {
		if keep(r) {
			out.Exports = append(out.Exports, r)
		}
	}
	if err := login(); err != nil {
		return nil, nil, release, err
	}
	if s3Key != nil && !t.Isolated {
		if os.Getenv("AWS_ACCESS_KEY_ID") != "" {
			warn("Kild's environment sets AWS_ACCESS_KEY_ID, which BuildKit prefers over the S3 cache's keys; unset it in the kild service if the cache is refused")
		}
		release, err = gateOf(t.AWSCreds).acquire(ctx, t.AWSCreds, t.AWSProfile, s3Key, func() { warn("waiting for a build that uses other S3 cache keys") })
		if err != nil {
			return nil, nil, func() {}, err
		}
	}
	return out, env, release, nil
}

// writeNoLogins writes a docker config without a login. It names one registry:
// with none at all, Docker's library looks for a credential store of the machine's.
func writeNoLogins(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, diskHint(err))
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"auths":{"none.invalid":{}}}`), 0o600); err != nil {
		return "", fmt.Errorf("write the build's empty registry logins: %w", diskHint(err))
	}
	return dir, nil
}

// dockerAuth is a login as a docker config has it; without a user name the
// password is an identity token.
func dockerAuth(user, password string) map[string]any {
	if user == "" {
		return map[string]any{"identitytoken": password}
	}
	return map[string]any{"auth": base64.StdEncoding.EncodeToString([]byte(user + ":" + password))}
}

// writeDockerConfig writes a docker config dir holding the user's own config
// ($DOCKER_CONFIG or ~/.docker, so pushes keep their logins) plus auths. For
// push, where the image goes, the user's own login stays: one for base images
// may be allowed to read only.
func writeDockerConfig(dir string, auths map[string]any, push string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, diskHint(err))
	}
	base := os.Getenv("DOCKER_CONFIG")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".docker")
	}
	cfg := map[string]any{}
	if b, err := os.ReadFile(filepath.Join(base, "config.json")); err == nil {
		_ = json.Unmarshal(b, &cfg) // unreadable: the cache logins alone
	}
	as, _ := cfg["auths"].(map[string]any)
	if as == nil {
		as = map[string]any{}
	}
	helpers, _ := cfg["credHelpers"].(map[string]any)
	for host, a := range auths {
		push := host == push
		if host == "docker.io" {
			host = "https://index.docker.io/v1/" // the only name Docker's own config knows it by
		}
		if push && (as[host] != nil || helpers[host] != nil) {
			continue
		}
		as[host] = a
		delete(helpers, host) // a helper would win over the login
	}
	cfg["auths"] = as
	// shortcut: a global credsStore still wins over these logins; set the cache login in that store instead until this writes credHelpers.
	b, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), b, 0o600); err != nil {
		return "", fmt.Errorf("write the build's registry login: %w", diskHint(err))
	}
	return dir, nil
}

// credGate lets builds that share S3 keys run together; others wait for the file.
// shortcut: in-process only (built-in builders share the kild process); an external b-* plugin process with other S3 keys could race, upgrade to a file lock if those ship.
type credGate struct {
	mu   sync.Mutex
	key  string
	n    int
	free chan struct{}
}

var awsGates sync.Map // by file: the shared daemon has one, and each daemon of a build with limits

func gateOf(file string) *credGate {
	g, _ := awsGates.LoadOrStore(file, &credGate{})
	return g.(*credGate)
}

func (g *credGate) acquire(ctx context.Context, file, profile string, sec map[string]string, waiting func()) (func(), error) {
	for k, v := range sec {
		if strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("the S3 cache's %s contains a line break; fix it in the bc/s3 instance", k)
		}
	}
	b, _ := json.Marshal(sec)
	key := file + "\x00" + string(b)
	told := false
	for {
		g.mu.Lock()
		if g.n == 0 || g.key == key {
			if g.n == 0 {
				body := fmt.Sprintf("[%s]\naws_access_key_id = %s\naws_secret_access_key = %s\n", profile, sec["access_key_id"], sec["secret_access_key"])
				if tok := sec["session_token"]; tok != "" {
					body += "aws_session_token = " + tok + "\n"
				}
				if err := writePrivate(file, body); err != nil {
					g.mu.Unlock()
					return nil, err
				}
				g.key, g.free = key, make(chan struct{})
			}
			g.n++
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					defer g.mu.Unlock()
					if g.n--; g.n == 0 {
						_ = os.Remove(file)
						close(g.free)
					}
				})
			}, nil
		}
		ch := g.free
		g.mu.Unlock()
		if !told {
			waiting()
			told = true
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// writePrivate writes a 0600 file atomically.
func writePrivate(path, body string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), diskHint(err))
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		return fmt.Errorf("write the S3 cache credentials: %w", diskHint(err))
	}
	return os.Rename(tmp, path)
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
