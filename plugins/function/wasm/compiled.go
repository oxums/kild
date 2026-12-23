package wasm

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/internal/isolate"
)

// Compiled code from another runner (core/functions/compiled.go). This side
// only carries it: the runner process checks the signature over the bytes it
// loads (tools/f-wasm/src/cache.rs), because the file lies where that process
// may write, and what is wrong is compiled as if nothing had come. The
// signature is kept with the function, where it may not.

const compiledType = "application/vnd.kild.wasm.compiled"

// compiledSpec is Compiled of tools/f-wasm/src/config.rs.
type compiledSpec struct {
	Path      string `json:"path"`
	Target    string `json:"target"`
	Key       string `json:"key"`
	Signature string `json:"signature"`
}

// blob describes compiled code as the file it is.
func blob(c *functionv1.Compiled) *functionv1.Artifact {
	return &functionv1.Artifact{Digest: c.GetDigest(), Size: c.GetSize(), MediaType: compiledType}
}

// checkCompiled says what is wrong with a description of compiled code.
func checkCompiled(c *functionv1.Compiled, cfg *Config) error {
	switch {
	case !digestRe.MatchString(c.Digest):
		return fmt.Errorf("%q is not a digest", c.Digest)
	case c.Size == 0 || c.Size > cfg.CacheBytes:
		return fmt.Errorf("it has %d bytes, and the runner's compile cache takes %d (cacheBytes in the runner's settings)", c.Size, cfg.CacheBytes)
	case len(c.PublicKey) != ed25519.PublicKeySize || len(c.Signature) != ed25519.SignatureSize:
		return errors.New("it is not signed")
	}
	return nil
}

func (r *Runner) compiledSpec(c *functionv1.Compiled) *compiledSpec {
	if c == nil {
		return nil
	}
	return &compiledSpec{r.arts.path(c.Digest), c.Target, hex.EncodeToString(c.PublicKey), hex.EncodeToString(c.Signature)}
}

// spoiled looks at how p loaded function id with the compiled code it came
// with: a file that was not right goes, so that a good one can come.
func (r *Runner) spoiled(p *proc, id string, m *functionv1.Manifest) {
	p.mu.Lock()
	why := p.unused[id]
	delete(p.unused, id)
	p.mu.Unlock()
	if why == "" || m.Artifact.GetCompiled() == nil {
		return
	}
	r.log.Warn("compiled code from Kild's shared cache was not used, and the function was compiled here instead", "function", id, "why", why)
	r.arts.drop(m.Artifact.Compiled.Digest)
}

// CompileArtifact compiles for other runners too, in a process of its own that
// knows no secret and gives up files and sockets before it reads the component.
func (s *service) CompileArtifact(ctx context.Context, req *connect.Request[functionv1.CompileArtifactRequest], st *connect.ServerStream[functionv1.CompileArtifactResponse]) error {
	r, art, target := s.r, req.Msg.Artifact, req.Msg.Target
	cfg := r.settings()
	if field, _, err := checkArtifact(art, cfg.MaxArtifactBytes); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: %w", field, err))
	}
	if r.store() == nil {
		return errNotReady
	}
	p := r.current()
	if p == nil || target == "" || !slices.Contains(p.targets, target) {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("this runner does not compile for %q: it has another processor, version or settings, or does not run yet", target))
	}
	limit := ms(cfg.CompileTimeoutMs)
	ctx, cancel := context.WithTimeoutCause(ctx, limit, fmt.Errorf("the component was not compiled within %s: raise compileTimeoutMs in the runner's settings", limit))
	defer cancel()
	// One at a time: each takes some hundred MiB, next to the compiler of the
	// runner process. No function has this id.
	free, err := r.lockFn(ctx, "\x00compile")
	if err != nil {
		return connect.NewError(connect.CodeDeadlineExceeded, context.Cause(ctx))
	}
	defer free()
	if !r.arts.has(art) {
		return connect.NewError(connect.CodeNotFound, errors.New("the runner does not have this component: send it with PutArtifact first"))
	}
	code, err := r.arts.read(art.Digest)
	if err != nil {
		r.arts.drop(art.Digest)
		return connect.NewError(connect.CodeNotFound, err)
	}
	out, err := precompile(ctx, p.bin.path, cfg, target, code)
	switch {
	case ctx.Err() != nil:
		return connect.NewError(connect.CodeDeadlineExceeded, context.Cause(ctx))
	case err != nil:
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	for c := range slices.Chunk(out, 256<<10) {
		if err := st.Send(&functionv1.CompileArtifactResponse{Chunk: c, Size: uint64(len(out))}); err != nil {
			return err
		}
	}
	return nil
}

// read returns the component's bytes once they are the ones its name says: the
// runner process may write to this directory, and what is compiled from them
// gets signed as this component's.
func (a *artifacts) read(digest string) ([]byte, error) {
	b, err := a.root.ReadFile(fileOf(digest))
	if err != nil {
		return nil, fmt.Errorf("the component cannot be read: %w", err)
	}
	if sum := sha256.Sum256(b); "sha256:"+hex.EncodeToString(sum[:]) != digest {
		return nil, errors.New("the component on disk changed: send it again")
	}
	return b, nil
}

// capped keeps what a process writes, up to max bytes.
type capped struct {
	bytes.Buffer
	max uint64
}

func (c *capped) Write(b []byte) (int, error) {
	if uint64(c.Len()+len(b)) > c.max { //nolint:gosec // not negative
		return 0, fmt.Errorf("the compiled code is over %d bytes (cacheBytes in the runner's settings)", c.max)
	}
	return c.Buffer.Write(b)
}

// precompile runs `f-wasm precompile`.
func precompile(ctx context.Context, bin string, cfg *Config, target string, component []byte) ([]byte, error) {
	order, err := json.Marshal(map[string]any{"target": target, "maxBytes": cfg.MaxArtifactBytes, "memoryBytes": cfg.CompileMemoryBytes, "threads": cfg.CompileJobs, "sandbox": cfg.Sandbox})
	if err != nil {
		return nil, err
	}
	// On Linux the process dies with the thread that started it (proc.go).
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd := exec.CommandContext(ctx, bin, "precompile") //nolint:gosec // the configured runner binary
	out, stderr := &capped{max: cfg.CacheBytes}, &capped{max: 64 << 10}
	cmd.Dir, cmd.Env, cmd.WaitDelay = os.TempDir(), processEnv(), 5*time.Second
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(slices.Concat(order, []byte("\n"), component)), out, stderr
	isolate.SetProcAttrs(cmd)
	err = cmd.Start()
	if err == nil {
		isolate.TieToServer(cmd)
		err = cmd.Wait()
	}
	if err != nil {
		if said := strings.TrimSpace(stderr.String()); said != "" {
			return nil, fmt.Errorf("compiling it in a process of its own failed (%w): %s. If it ran out of memory, raise compileMemoryBytes in the runner's settings", err, said)
		}
		return nil, fmt.Errorf("compiling it in a process of its own failed: %w. If it ran out of memory, raise compileMemoryBytes in the runner's settings", err)
	}
	return out.Bytes(), nil
}
