//go:build !usercli

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
)

// Regression: the import target opener knew only sqlite and postgres, and read
// store.url with Get, which masks secret settings, so no Postgres or MariaDB
// target could be opened. The MariaDB URL below names no database: getting
// that exact complaint proves the engine is supported and the URL arrived intact.
func TestOpenTargetStoreReadsEngineAndURL(t *testing.T) {
	cfg := config.NewResolver(nil, map[string]any{"store.engine": "mariadb", "store.url": "mariadb://kild:pw@127.0.0.1:1/"})
	_, err := openTargetStore(context.Background(), t.TempDir(), cfg, nil)
	if err == nil || !strings.Contains(err.Error(), "names no database") {
		t.Fatalf("err = %v, want the MariaDB opener's \"names no database\"", err)
	}
}

func TestMasterFromRecoveryKey(t *testing.T) {
	key := secrets.NewKey()
	p := filepath.Join(t.TempDir(), "kild-recovery-key.txt")
	if err := os.WriteFile(p, []byte(secrets.RecoveryFile(key, "Acme", time.Now())), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string]importFlags{
		"recovery file":          {keyFile: p},
		"code, lowercase spaced": {code: strings.ToLower(strings.ReplaceAll(secrets.RecoveryCode(key), "-", " "))},
	} {
		got, err := masterFrom(in)
		if err != nil || !bytes.Equal(got, key) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var ce *cliError
	if _, err := masterFrom(importFlags{code: "not-a-code"}); !errors.As(err, &ce) || ce.Code != "bad_recovery_key" {
		t.Fatalf("bad code: %v", err)
	}
	// Regression: an unreadable recovery file made a new random key, wrote it to
	// ./keys/master.key and returned it as if it had come from the file.
	t.Chdir(t.TempDir())
	if err := os.WriteFile("wrong.txt", []byte("Saved at: today\n\nnot a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if k, err := masterFrom(importFlags{keyFile: "wrong.txt"}); k != nil || !errors.As(err, &ce) || ce.Code != "bad_recovery_key" {
		t.Fatalf("wrong recovery file: key returned %v, err %v", k != nil, err)
	}
	if _, err := os.Stat("keys"); err == nil {
		t.Fatal("a key file was written to the current folder")
	}
}

func TestDownloadResumesAndChecks(t *testing.T) {
	body := bytes.Repeat([]byte("kildx-export-"), 50_000)
	sum := sha256.Sum256(body)
	var calls atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 { // the first connection drops half-way
			w.Header().Set("Content-Length", "650000")
			_, _ = w.Write(body[:200_000])
			panic(http.ErrAbortHandler)
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	})
	out := filepath.Join(t.TempDir(), "x.kildx")
	var last int64
	if err := download(context.Background(), c, "/dl", out, hex.EncodeToString(sum[:]), int64(len(body)), func(n int64) { last = n }); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(out)
	if !bytes.Equal(got, body) || calls.Load() != 2 || last != int64(len(body)) {
		t.Fatalf("resumed download: %d bytes, %d calls", len(got), calls.Load())
	}
	var ce *cliError
	err := download(context.Background(), c, "/dl", out+"2", strings.Repeat("0", 64), int64(len(body)), func(int64) {})
	if !errors.As(err, &ce) || ce.Code != "checksum_mismatch" {
		t.Fatalf("checksum: %v", err)
	}
	if _, err := os.Stat(out + "2.part"); err == nil {
		t.Fatal("a damaged download was left behind")
	}
}

// kild import is shared with the data agent's compose/env importer: the
// instance restore runs on a file argument, the subcommands stay.
func TestImportCommandRestoresAndKeepsComposeImport(t *testing.T) {
	var imp *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "import" {
			if imp != nil {
				t.Fatal("two root commands named import")
			}
			imp = c
		}
	}
	if imp == nil || imp.RunE == nil || imp.Flags().Lookup("data-dir") == nil || imp.Flags().Lookup("recovery-code") == nil {
		t.Fatalf("import does not restore instances: %+v", imp)
	}
	for _, sub := range []string{"compose", "env"} {
		if c, _, err := imp.Find([]string{sub}); err != nil || c.Name() != sub {
			t.Errorf("kild import %s lost: %v", sub, err)
		}
	}
	if c, args, err := root.Find([]string{"import", "backup.kildx"}); err != nil || c != imp || len(args) != 1 {
		t.Errorf("kild import <file> resolves to %v %v %v", c, args, err)
	}
}
