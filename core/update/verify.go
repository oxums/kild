package update

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lu2000luk/kild/core/config"
)

// Signer checks the cosign signature of a release's SHA256SUMS, the same way
// scripts/install.sh does (cosign verify-blob, keyless or with a key).
type Signer struct {
	Mode     string // auto | require | off
	Cosign   string
	Key      string
	Identity string
	Issuer   string
}

// NewSigner reads the trusted settings.
func NewSigner() Signer {
	r, c := trustedConfig(), config.Instance
	return Signer{Mode: SetSignature.Get(r, c), Cosign: SetCosign.Get(r, c), Key: SetCosignKey.Get(r, c),
		Identity: SetCosignIdentity.Get(r, c), Issuer: SetCosignIssuer.Get(r, c)}
}

// SigResult says what the check did; Warning is set when it was skipped in auto mode.
type SigResult struct {
	Verified bool   `json:"verified"`
	Warning  string `json:"warning,omitempty"`
}

// Verify checks dir/SHA256SUMS against the signature files fetched next to it
// (SHA256SUMS.sigstore.json, or SHA256SUMS.sig + SHA256SUMS.pem).
func (s Signer) Verify(ctx context.Context, dir string) (SigResult, error) {
	if s.Mode == "off" {
		return SigResult{Warning: "signature not checked (update.signature=off); the checksum was verified"}, nil
	}
	sums := filepath.Join(dir, "SHA256SUMS")
	var args []string
	switch {
	case exists(sums + ".sigstore.json"):
		args = []string{"--bundle", sums + ".sigstore.json"}
	case exists(sums+".sig") && (exists(sums+".pem") || s.Key != ""):
		args = []string{"--signature", sums + ".sig"}
		if s.Key == "" {
			args = append(args, "--certificate", sums+".pem")
		}
	}
	if args == nil {
		if s.Mode == "require" {
			return SigResult{}, &Error{Code: CodeSignatureNeeded, What: "the release is not signed",
				Why: "update.signature=require, and there is no SHA256SUMS.sigstore.json (or .sig) next to SHA256SUMS",
				Fix: "use an official release, or publish the signature on your mirror (cosign sign-blob --bundle SHA256SUMS.sigstore.json SHA256SUMS)"}
		}
		return SigResult{Warning: "not signed: the release has no SHA256SUMS.sigstore.json (the checksum was verified)"}, nil
	}
	bin, err := exec.LookPath(s.Cosign)
	if err != nil {
		if s.Mode == "require" {
			return SigResult{}, &Error{Code: CodeSignatureNeeded, Err: err, What: "cosign is not installed, so the signature cannot be checked",
				Why: "update.signature=require asks for a verified signature",
				Fix: "install cosign (https://docs.sigstore.dev/cosign/system_config/installation/) or set KILD_UPDATE_COSIGN_PATH to it, then retry: sudo kild update apply"}
		}
		return SigResult{Warning: "signature not checked: cosign is not installed (the checksum was verified; set update.signature=require to insist)"}, nil
	}
	if s.Key != "" {
		args = append(args, "--key", s.Key)
	} else {
		args = append(args, "--certificate-identity-regexp", s.Identity, "--certificate-oidc-issuer", s.Issuer)
	}
	cmd := exec.CommandContext(ctx, bin, append(append([]string{"verify-blob"}, args...), sums)...) //nolint:gosec // cosign from a trusted setting
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return SigResult{}, ctx.Err()
		}
		msg := strings.TrimSpace(out.String())
		if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
			msg = msg[i+1:]
		}
		return SigResult{}, &Error{Code: CodeSignature, Err: err, What: "the release signature does not verify, so nothing was installed",
			Why: msg + ". The checksums were not signed by Kild's release workflow (or update.cosign.key), or they changed after signing",
			Fix: "do not install this release. Retry later: sudo kild update apply; if it repeats, report it with the cosign output above"}
	}
	return SigResult{Verified: true}, nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return !errors.Is(err, os.ErrNotExist) && err == nil
}
