//go:build !usercli

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
)

// TestCLIMainCutOffOnHost: the command needs the data directory and nothing else, not even the master key,
// which may be somewhere safer. It says which database it changes, asks first, and leaves word for the server.
func TestCLIMainCutOffOnHost(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db := filepath.Join(dir, "kild.db")
	fails := func(code string, err error) *cliError {
		t.Helper()
		ce, ok := errors.AsType[*cliError](err)
		if !ok || ce.Code != code {
			t.Fatalf("%v, want %s", err, code)
		}
		return ce
	}
	_, err := runMain(t, nil, true, "cut-off", "--data", dir)
	if e := fails("no_database", err); !strings.Contains(e.What, db) {
		t.Errorf("it does not say where it looked: %s", e.What)
	}
	if _, err := os.Stat(db); err == nil {
		t.Fatal("it made an empty database there")
	}

	boot, err := bootConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := openConfiguredStore(ctx, dir, boot, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = runMain(t, nil, true, "cut-off", "--data", dir)
	_ = fails("no_main", err)
	if err := st.CreateSSOProvider(ctx, &domain.SSOProvider{ID: domain.SSOMain, Kind: domain.SSOOIDC, Name: "Frankfurt", Issuer: "https://fra.example" + sso.IssuerPath, ClientID: "kild_x", ClientSecret: "sealed", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.Tx(ctx, func(tx store.Tx) error {
		return tx.PutRecord(ctx, &store.Record{Kind: sso.KindMain, ID: domain.SSOMain, Scope: "instance", Data: []byte(`{"epoch":"e","instance":"ins_0000000000000000000000000a"}`)})
	}); err != nil {
		t.Fatal(err)
	}
	const unused = "No running Kild has this database open"
	on := func() bool {
		t.Helper()
		pv, err := st.GetSSOProvider(ctx, domain.SSOMain)
		if err != nil {
			t.Fatal(err)
		}
		return pv.Enabled && pv.ClientSecret != ""
	}
	out, err := runMain(t, nil, false, "cut-off", "--data", dir) // open beside the command, as a running server has it
	if e := fails("confirmation_required", err); !on() || !strings.HasPrefix(e.Cmd, "sudo kild peers main cut-off --data ") {
		t.Errorf("without a yes: %+v", e)
	}
	if !strings.Contains(out, "Database: "+db) || strings.Contains(out, unused) {
		t.Errorf("the question:\n%s", out)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if out, _ = runMain(t, nil, false, "cut-off", "--data", dir); !strings.Contains(out, unused) {
		t.Errorf("nobody uses this one, and it does not say so:\n%s", out)
	}
	if st, err = openConfiguredStore(ctx, dir, boot, nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if out, err := runMain(t, nil, true, "cut-off", "--data", dir); err != nil || on() || !strings.Contains(out, "Frankfurt is cut off") || !strings.Contains(out, "In "+db) {
		t.Errorf("%v\n%s", err, out)
	}
	left, err := st.ClaimJobs(ctx, "test", []string{sso.JobCutOff}, 5, time.Now().Add(time.Second), time.Minute)
	if err != nil || len(left) != 1 || string(left[0].Args) != `"Frankfurt"` {
		t.Errorf("the server that runs beside it hears of %+v %v", left, err)
	}

	// The command to run as root keeps the database of the environment, and does not print its address.
	if got, want := asRoot(cutOffCommand, "/var/lib/kild"), "sudo kild peers main cut-off --data /var/lib/kild"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	t.Setenv("KILD_STORE_ENGINE", "postgres")
	t.Setenv("KILD_STORE_URL", "postgres://kild:very-secret@db/kild")
	if got, want := asRoot(cutOffCommand, "/var/lib/kild"), "sudo --preserve-env=KILD_STORE_ENGINE,KILD_STORE_URL kild peers main cut-off --data /var/lib/kild"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// TestCLIMainCutOffOnHostJSON: for a script, in the shape of the API's answer.
func TestCLIMainCutOffOnHostJSON(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	was, wasOut := cutOffHere, os.Stdout
	defer func() { cutOffHere, os.Stdout, flagJSON = was, wasOut, false }()
	cutOffHere = func(context.Context, string, func(hostCut) error) (*hostCut, error) {
		return &hostCut{State: "cut_off", Name: "Frankfurt", End: &apiMainEnd{Sessions: 1, Accounts: 2}, Database: "x", InUse: true}, nil
	}
	os.Stdout, flagJSON = w, true
	_, err = runMain(t, nil, true, "cut-off", "--data", t.TempDir())
	_ = w.Close()
	var got struct {
		State, Name, Database string
		InUse                 bool
		End                   struct{ Sessions, Accounts int }
	}
	if jerr := json.NewDecoder(r).Decode(&got); err != nil || jerr != nil || got.State != "cut_off" || got.Name != "Frankfurt" || !got.InUse || got.Database != "x" || got.End.Sessions != 1 || got.End.Accounts != 2 {
		t.Errorf("%v %v %+v", err, jerr, got)
	}
}
