package functions

// The shared compile cache (D367): what one runner of WebAssembly functions
// compiled, others of the same target load instead of compiling it again.
//
// Compiled code is native code, and to load it is to run it outside every
// sandbox. So it has one way only: a runner on this very machine compiles, in a
// process that runs no function; Kild signs the result together with the
// component's digest and the target; and Kild hands it to a runner over the
// runner's own connection. A runner never offers code to anybody, one on
// another machine is never asked for any, and each checks the signature over
// the bytes it loads. Whatever goes wrong on the way costs only time: the
// runner compiles the component itself, as it does without this file.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

var (
	SetCacheShared = config.NewBool("functions.wasm.cache.shared", true, config.GroupOf("Functions"), config.IsAdvanced(),
		config.Desc("Share compiled functions", "Compile a WebAssembly function once for all runners with the same processor features, instead of once on each. Counts from the second f/wasm instance on. Kild signs what is shared and every runner checks the signature before it loads it. Off: each runner compiles for itself."))
	SetCacheBytes = config.NewInt("functions.wasm.cache.max_bytes", 5<<30, config.UnitOf("B"), config.Range(1<<20, 1<<40), config.GroupOf("Functions"), config.IsAdvanced(),
		config.Desc("Shared compiled functions, disk space", "How much compiled code Kild keeps to hand to runners (wasm-compiled in its data directory). When it is full, what was not used for the longest time goes first and is compiled again when it is needed."))
)

const (
	// compiledFormat is the first line of what is signed; tools/f-wasm/src/cache.rs has the same.
	compiledFormat = "kild-wasm-compiled-v1"
	mediaCompiled  = "application/vnd.kild.wasm.compiled"
	// wasmRunner is the one component whose compiler is trusted: it ships with Kild.
	wasmRunner = "f/wasm"
)

// compiledKey signs compiled code. It is derived from the key that signs the
// functions' triggers, which never leaves the server.
func (s *Service) compiledKey() ed25519.PrivateKey {
	m := hmac.New(sha256.New, s.TokenKey())
	m.Write([]byte(compiledFormat))
	return ed25519.NewKeyFromSeed(m.Sum(nil))
}

// signedText is what a signature covers. Digests, targets and numbers have no
// line feed, so no two of them read the same.
func signedText(component, target string, code []byte) []byte {
	return fmt.Appendf(nil, "%s\n%s\n%s\n%s\n%d", compiledFormat, component, target, digestOf(code), len(code))
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// offerCompiled adds compiled code to m when there is some for runner, and
// returns its bytes for a runner that lacks them. nil: the runner compiles.
// Without compile only code that is already there counts.
func (s *Service) offerCompiled(ctx context.Context, runner string, m *functionv1.Manifest, a *Artifact, compile bool) []byte {
	art := m.GetArtifact()
	if art == nil || a == nil || art.Native || s.CompiledDir == "" || strings.HasSuffix(m.FunctionId, devSuffix) || !SetCacheShared.Get(s.Config, config.Instance) {
		return nil
	}
	caps, err := s.lastCaps(ctx, runner)
	if err != nil {
		return nil
	}
	target := caps.GetCompiledTarget()
	if m.GetLimits().GetFuel() > 0 {
		target = caps.GetCompiledFuelTarget()
	}
	if !goodTarget(target) {
		return nil
	}
	makers, takers := s.sharers(ctx, target)
	if takers < 2 {
		return nil // nobody to share with
	}
	key := s.compiledKey()
	code, sig := s.keptCompiled(art.Digest, target, key)
	if code == nil {
		if len(makers) == 0 || !compile {
			return nil // only runners elsewhere have this kind of processor
		}
		v, err, _ := s.sharing.Do(art.Digest+" "+target, func() (any, error) { return s.makeCompiled(ctx, makers, m, a, target) })
		if err != nil {
			s.Log.Info("no shared compiled code for a function: its runner compiles it", "function", m.FunctionId, "err", err)
			return nil
		}
		code = v.([]byte)
		sig = ed25519.Sign(key, signedText(art.Digest, target, code))
		s.keepCompiled(art.Digest, target, sig, code)
	}
	art.Compiled = &functionv1.Compiled{Digest: digestOf(code), Size: uint64(len(code)), Target: target, PublicKey: key.Public().(ed25519.PublicKey), Signature: sig}
	return code
}

// goodTarget: a name of words, dots and digits, as f-wasm makes them.
func goodTarget(t string) bool {
	return t != "" && len(t) < 200 && !strings.ContainsFunc(t, func(r rune) bool { return r != '.' && (r < '0' || r > '9') && (r < 'a' || r > 'z') })
}

// sharers are the runners on this machine that can compile for target, and how
// many runners, wherever they are, load what is compiled for it.
func (s *Service) sharers(ctx context.Context, target string) (makers []string, takers int) {
	runners, err := s.Runners(ctx)
	if err != nil {
		return nil, 0
	}
	for _, ri := range runners {
		if !ri.Enabled || ri.Component != wasmRunner {
			continue
		}
		caps, err := s.lastCaps(ctx, ri.ID)
		if err != nil || caps.GetCompiledTarget() != target && caps.GetCompiledFuelTarget() != target {
			continue
		}
		takers++
		if onServer(ri) {
			makers = append(makers, ri.ID)
		}
	}
	return makers, takers
}

// onServer: a runner on another machine is never asked to compile, because what
// it answered would run on all of them.
func onServer(ri *domain.ComponentInstance) bool { return ri.NodeID == "" }

// makeCompiled has one of makers compile m's component.
func (s *Service) makeCompiled(ctx context.Context, makers []string, m *functionv1.Manifest, a *Artifact, target string) ([]byte, error) {
	var errs []error
	for _, id := range makers {
		c, err := s.Client(id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ask := func() ([]byte, error) {
			art := &functionv1.Artifact{Digest: m.Artifact.Digest, Size: m.Artifact.Size, MediaType: m.Artifact.MediaType, Ref: m.Artifact.Ref}
			st, err := c.CompileArtifact(ctx, connect.NewRequest(&functionv1.CompileArtifactRequest{Artifact: art, Target: target}))
			if err != nil {
				return nil, err
			}
			defer func() { _ = st.Close() }()
			var code []byte
			var size uint64
			for st.Receive() {
				size = st.Msg().Size
				if code = append(code, st.Msg().Chunk...); int64(len(code)) > int64(SetCacheBytes.Get(s.Config, config.Instance)) {
					return nil, fmt.Errorf("the compiled code is larger than %s", SetCacheBytes.Key)
				}
			}
			if err := st.Err(); err != nil {
				return nil, err
			}
			if len(code) == 0 || uint64(len(code)) != size {
				return nil, fmt.Errorf("the runner sent %d bytes of code and announced %d", len(code), size)
			}
			return code, nil
		}
		code, err := ask()
		if connect.CodeOf(err) == connect.CodeNotFound {
			if err = s.putArtifact(ctx, c, m, a); err == nil {
				code, err = ask()
			}
		}
		if err == nil {
			return code, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", id, err))
	}
	return nil, errors.Join(errs...)
}

// ---- on disk: one file for each component and target, the signature first ----

func (s *Service) compiledFile(component, target string) string {
	sum := sha256.Sum256([]byte(component + "\n" + target))
	return filepath.Join(s.CompiledDir, hex.EncodeToString(sum[:]))
}

// keptCompiled reads compiled code and checks it as the runner will: a file
// that was changed is thrown away and the component compiled again.
func (s *Service) keptCompiled(component, target string, key ed25519.PrivateKey) (code, sig []byte) {
	file := s.compiledFile(component, target)
	b, err := os.ReadFile(file) //nolint:gosec // a hash in Kild's own directory
	if err != nil {
		return nil, nil
	}
	if len(b) > ed25519.SignatureSize {
		sig, code = b[:ed25519.SignatureSize], b[ed25519.SignatureSize:]
		if ed25519.Verify(key.Public().(ed25519.PublicKey), signedText(component, target, code), sig) {
			now := time.Now()
			_ = os.Chtimes(file, now, now) // used last
			return code, sig
		}
	}
	s.Log.Warn("a file of shared compiled code does not match its signature: it was damaged or changed (or functions.trigger.token_key is a new one). It is deleted and the component compiled again", "file", file)
	_ = os.Remove(file)
	return nil, nil
}

// keepCompiled stores compiled code and makes room for it. Without room or
// rights the code is used once and compiled again next time.
func (s *Service) keepCompiled(component, target string, sig, code []byte) {
	file := s.compiledFile(component, target)
	err := os.MkdirAll(s.CompiledDir, 0o700)
	var tmp *os.File
	if err == nil {
		tmp, err = os.CreateTemp(s.CompiledDir, "new-*") // 0600
	}
	if err == nil {
		_, err = tmp.Write(sig)
		if err == nil {
			_, err = tmp.Write(code)
		}
		err = errors.Join(err, tmp.Close())
		if err == nil {
			err = os.Rename(tmp.Name(), file)
		}
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}
	if err != nil {
		s.Log.Warn("compiled code could not be kept, so the next runner that needs it waits for it to be compiled again. Check that the disk has room and that Kild's user may write there", "dir", s.CompiledDir, "err", err)
		return
	}
	s.pruneCompiled(file)
}

// pruneCompiled removes what was not used for the longest time until the rest
// is within functions.wasm.cache.max_bytes, and what an unfinished write left.
func (s *Service) pruneCompiled(keep string) {
	entries, err := os.ReadDir(s.CompiledDir)
	if err != nil {
		return
	}
	var files []os.FileInfo
	var total int64
	for _, e := range entries {
		st, err := e.Info()
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		if strings.HasPrefix(e.Name(), "new-") {
			if time.Since(st.ModTime()) > time.Hour {
				_ = os.Remove(filepath.Join(s.CompiledDir, e.Name()))
			}
			continue
		}
		files, total = append(files, st), total+st.Size()
	}
	slices.SortFunc(files, func(a, b os.FileInfo) int { return cmp.Compare(a.ModTime().UnixNano(), b.ModTime().UnixNano()) })
	for _, f := range files {
		if total <= int64(SetCacheBytes.Get(s.Config, config.Instance)) {
			return
		}
		if f.Name() != filepath.Base(keep) && os.Remove(filepath.Join(s.CompiledDir, f.Name())) == nil {
			total -= f.Size()
		}
	}
}

// putCompiled sends a runner the compiled code m names.
func (s *Service) putCompiled(ctx context.Context, to artifactTaker, m *functionv1.Manifest, code []byte) error {
	c := m.Artifact.Compiled
	return send(ctx, to, &functionv1.Artifact{Digest: c.Digest, Size: c.Size, MediaType: mediaCompiled, Ref: m.Artifact.Ref}, bytes.NewReader(code))
}
