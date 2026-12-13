package secrets

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecoveryCodeRoundTrip(t *testing.T) {
	key := NewKey()
	code := RecoveryCode(key)
	if len(code) != 52+12 || strings.Count(code, "-") != 12 {
		t.Fatalf("unexpected format %q", code)
	}
	for _, in := range []string{code, strings.ToLower(code), strings.ReplaceAll(code, "-", ""), "  " + strings.ReplaceAll(code, "-", " ") + "\n"} {
		got, err := parseKey([]byte(in))
		if err != nil || string(got) != string(key) {
			t.Fatalf("parse %q: %v", in, err)
		}
	}
	if !strings.Contains(RecoveryFile(key, "Kild", time.Now()), code) {
		t.Fatal("recovery file lacks the code")
	}
}

func txOf(ks KeyStore) Txer {
	return func(ctx context.Context, fn func(KeyStore) error) error { return fn(ks) }
}

func TestRotate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	oldKey, _, _, err := LoadMasterKey(dir, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	kr, _ := New(oldKey)
	ks := newMemKeys()
	sealed, err := kr.Seal(ctx, ks, Project("p1"), "ad", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kr.Seal(ctx, ks, Instance, "ad", []byte("x")); err != nil {
		t.Fatal(err)
	}

	res, err := Rotate(ctx, dir, kr, txOf(ks), time.Unix(1700000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Rewrapped != 2 || res.NewKeyID == res.OldKeyID || kr.PrimaryID() != res.NewKeyID {
		t.Fatalf("result %+v, primary %s", res, kr.PrimaryID())
	}
	// The key file now holds the new key; the old one is kept; nothing is pending.
	loaded, _, _, err := LoadMasterKey(dir, func(string) string { return "" })
	if err != nil || string(loaded) != string(res.NewKey) {
		t.Fatalf("key file not replaced: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, PendingKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pending key left behind")
	}
	prev, err := LoadPreviousKeys(dir)
	if err != nil || len(prev) != 1 || string(prev[0]) != string(oldKey) {
		t.Fatalf("previous keys: %d %v", len(prev), err)
	}
	// A fresh keyring with only the new key opens everything.
	fresh, _ := New(res.NewKey)
	if err := fresh.Verify(ctx, ks); err != nil {
		t.Fatal(err)
	}
	if pt, err := fresh.Open(ctx, ks, "ad", sealed); err != nil || string(pt) != "secret" {
		t.Fatalf("open after rotate: %q %v", pt, err)
	}
	// Forget: the old key is no longer used, so it goes.
	removed, kept, err := ForgetPrevious(ctx, dir, ks)
	if err != nil || len(removed) != 1 || len(kept) != 0 {
		t.Fatalf("forget: %v %v %v", removed, kept, err)
	}
}

func TestRotateFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	key, _, _, _ := LoadMasterKey(dir, func(string) string { return "" })
	kr, _ := New(key)
	ks := newMemKeys()
	if _, err := kr.Seal(ctx, ks, Instance, "ad", []byte("x")); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	_, err := Rotate(ctx, dir, kr, func(context.Context, func(KeyStore) error) error { return boom }, time.Now())
	if !errors.Is(err, boom) {
		t.Fatalf("want boom, got %v", err)
	}
	if kr.PrimaryID() != MasterKeyID(key) {
		t.Fatal("keyring not switched back")
	}
	loaded, _, _, _ := LoadMasterKey(dir, func(string) string { return "" })
	if string(loaded) != string(key) {
		t.Fatal("key file changed after a failed rotation")
	}
	if _, err := os.Stat(filepath.Join(dir, PendingKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pending key left behind")
	}
}

func TestRotateRefusesEnvKey(t *testing.T) {
	dir := t.TempDir()
	_, _, _, _ = LoadMasterKey(dir, func(string) string { return "" }) // a file key exists…
	kr := NewEphemeral()                                               // …but another key is in use
	if _, err := Rotate(context.Background(), dir, kr, txOf(newMemKeys()), time.Now()); err == nil {
		t.Fatal("rotated a key that does not come from the key file")
	}
}

func TestFinishRotation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	oldKey, _, _, _ := LoadMasterKey(dir, func(string) string { return "" })
	newKey := NewKey()
	if err := writeKeyFile(filepath.Join(dir, PendingKeyFile), newKey); err != nil {
		t.Fatal(err)
	}
	// Crash after the commit: data keys already use the new key.
	kr, _ := New(newKey)
	ks := newMemKeys()
	if _, err := kr.Seal(ctx, ks, Instance, "ad", []byte("x")); err != nil {
		t.Fatal(err)
	}
	prev, _ := LoadPreviousKeys(dir)
	all, _ := New(oldKey, prev...)
	if err := all.Verify(ctx, ks); err != nil {
		t.Fatal("pending key not loaded:", err)
	}
	got, err := FinishRotation(ctx, dir, ks)
	if err != nil || string(got) != string(newKey) {
		t.Fatalf("finish: %v", err)
	}
	loaded, _, _, _ := LoadMasterKey(dir, func(string) string { return "" })
	if string(loaded) != string(newKey) {
		t.Fatal("pending key not promoted")
	}
	// Crash before the commit: the pending key is unused and removed.
	if err := writeKeyFile(filepath.Join(dir, PendingKeyFile), NewKey()); err != nil {
		t.Fatal(err)
	}
	if got, err := FinishRotation(ctx, dir, ks); err != nil || got != nil {
		t.Fatalf("stale pending: %v %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, PendingKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale pending key kept")
	}
}
