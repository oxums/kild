//go:build !usercli

package main

// kild export / kild import: the whole instance in one encrypted file, and
// its restore onto a fresh host (core/dr, format in core/dr/README.md).
//
// Researched before designing (cited in the commit too):
//   - GitLab backup/restore: the secrets file is never inside the backup ("storing
//     encrypted information in the same location as its key defeats the purpose"),
//     restore needs the same version: here the archive never holds the master key, and
//     a newer export names the exact upgrade command.
//   - Gitea `dump` and Discourse/Mastodon restores: one file, one command, a printed
//     list of what to do after the restore.
//   - Vault/Consul snapshots with unseal/recovery keys, restic key files: a data key
//     wrapped per recipient (master key; optionally a scrypt passphrase).
//   - age (C2SP age.md): cleartext header with recipient stanzas, STREAM payload of
//     64 KiB chunks with a counter nonce and a last-chunk flag, so truncation is detected.
//   - The 3-2-1 rule and DR runbook practice (RPO/RTO, restore drills): `kild import
//     --check` verifies an export without writing; the summary reminds to copy it off-host.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dr"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/sqlite"

	"github.com/lu2000luk/kild/core/initsys"
)

// drCLI turns a dr.Error into the CLI's what/why/fix error.
func drCLI(err error) error {
	var e *dr.Error
	if errors.As(err, &e) {
		return &cliError{What: e.What, Why: e.Why, Fix: e.Fix, Cmd: e.Cmd, Code: e.Code, err: err}
	}
	return err
}

func readPassphrase(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, &cliError{What: "Cannot read the passphrase file", Why: err.Error(), Fix: "Pass a readable file with the passphrase on its first line.", Code: "passphrase_file", err: err}
	}
	p := strings.TrimRight(strings.SplitN(string(raw), "\n", 2)[0], "\r")
	if len(p) < 12 {
		return nil, &cliError{What: "The passphrase is too short", Why: fmt.Sprintf("It has %d characters; an export holds every project's data.", len(p)),
			Fix: "Use at least 12 characters, e.g. a generated one:", Cmd: "openssl rand -base64 24 > passphrase.txt", Code: "weak_passphrase"}
	}
	return []byte(p), nil
}

// binarySchemaVersion is the newest schema this binary migrates to.
func binarySchemaVersion(ctx context.Context) (int64, error) {
	dir, err := os.MkdirTemp("", "kild-schema-")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(dir) }() // throwaway database
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db")})
	if err != nil {
		return 0, err
	}
	defer func() { _ = st.Close() }() // throwaway database
	return st.SchemaVersion(ctx)
}

// fileSchemaVersion reads a SQLite database's schema version without migrating it.
func fileSchemaVersion(ctx context.Context, path string) (int64, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }() // read-only
	var v int64
	err = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&v)
	return v, err
}

type exportFlags struct {
	out, dataDir, passFile             string
	volumes, cfgSecrets, componentsAll bool
	poll                               time.Duration
}

func init() {
	var f exportFlags
	exp := &cobra.Command{
		Use:   "export [--out file|-]",
		Short: "Export the whole instance into one encrypted file",
		Long: `Writes kild-export-<instance>-<time>.kildx: the system database (secrets stay
encrypted), instance.yaml (secret settings left out unless --include-config-secrets)
and the router's certificates, encrypted for the instance master key. The file never
contains the master key: keep the recovery key (offered at setup, or Settings ›
Security) somewhere else. Restore it on a fresh host with kild import.

The folder appdata of the data directory is not in it: runs of workflows, issues and
visitor statistics. To take those along, copy it too while Kild is stopped.

Against a running server (default): the server makes the export (it also appears in
Settings › Backups) and the file is downloaded; needs an admin login or token.
Offline: --data-dir reads the data directory directly; it is safe while the server
runs (one consistent read snapshot), but the kild binary must match the server's.`,
		Example: `  kild export
  kild export --out /mnt/usb/kild.kildx --passphrase-file pass.txt
  sudo kild export --data-dir /var/lib/kild --out - | ssh backup 'cat > kild.kildx'`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pass, err := readPassphrase(f.passFile)
			if err != nil {
				return err
			}
			if f.dataDir != "" {
				return exportOffline(cmd.Context(), f, pass)
			}
			return exportOnline(cmd, f, pass)
		},
	}
	fl := exp.Flags()
	fl.StringVarP(&f.out, "out", "o", "", "file to write, or - for stdout (default: ./kild-export-<instance>-<time>.kildx)")
	fl.BoolVar(&f.volumes, "include-volumes", false, "also include volume backups (needs the backup service)")
	fl.BoolVar(&f.cfgSecrets, "include-config-secrets", false, "keep secret settings (store.url, tokens…) in the exported instance.yaml")
	fl.BoolVar(&f.componentsAll, "include-component-state", false, "offline only: include every component's state folder, not only the router's certificates")
	fl.StringVar(&f.passFile, "passphrase-file", "", "file whose first line is a passphrase that also opens the export (12+ characters)")
	fl.StringVar(&f.dataDir, "data-dir", "", "export offline from this data directory instead of through a server")
	fl.StringVar(&f.dataDir, "data", "", "alias of --data-dir")
	_ = fl.MarkHidden("data")
	fl.DurationVar(&f.poll, "poll-interval", time.Second, "how often to check a server-side export's progress")
	root.AddCommand(cli(clientFlags(exp)))

	var in importFlags
	imp := &cobra.Command{
		Use:   "import <file.kildx> --data-dir <dir>",
		Short: "Restore an instance export onto this host",
		Long: `Restores an export made by kild export into an empty data directory, in steps that
are each safe to repeat: verify the file and the key, check disk space, extract,
write the master key, write instance.yaml, load the database (SQLite, or Postgres /
MariaDB with --engine and --store-url), check every secret opens, restore component
state. A journal (<dir>/import.journal.json) lets a stopped import --resume or
--rollback; running it again after success does nothing.

The key: the recovery key of the exported instance (--recovery-key-file with the file
offered at setup, --recovery-code, or KILD_MASTER_KEY). A passphrase (if the export
has one) opens the file but cannot restore secrets on its own.`,
		Example: `  sudo kild import kild-export-acme-20261213-030000.kildx --data-dir /var/lib/kild --recovery-key-file kild-recovery-key-1a2b3c4d5e6f7a8b.txt
  kild import backup.kildx --check --recovery-code "ABCD-EFGH-…"
  sudo kild import backup.kildx --data-dir /var/lib/kild --recovery-code "…" --engine postgres --store-url postgres://kild:pw@db:5432/kild
  sudo kild import backup.kildx --data-dir /var/lib/kild --recovery-code "…" --resume
  sudo kild import --rollback --data-dir /var/lib/kild`,
		Args: cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				in.file = args[0]
			}
			return runImport(cmd.Context(), in)
		},
	}
	il := imp.Flags()
	il.StringVar(&in.dataDir, "data-dir", "", "the target data directory (must be empty, or use --force)")
	il.StringVar(&in.dataDir, "data", "", "alias of --data-dir")
	_ = il.MarkHidden("data")
	il.StringVar(&in.keyFile, "recovery-key-file", "", "the recovery key file of the exported instance (kild-recovery-key-<id>.txt)")
	il.StringVar(&in.code, "recovery-code", "", "the recovery code (XXXX-XXXX-…); prefer --recovery-key-file or KILD_MASTER_KEY, which stay out of shell history")
	il.StringVar(&in.passFile, "passphrase-file", "", "file whose first line is the export's passphrase")
	il.StringVar(&in.engine, "engine", "sqlite", "target system database: sqlite, postgres or mariadb")
	il.StringVar(&in.storeURL, "store-url", "", "target database URL for postgres or mariadb (also KILD_STORE_URL)")
	il.BoolVar(&in.force, "force", false, "move an existing data directory aside (<dir>.before-import-<time>) instead of refusing")
	il.BoolVar(&in.resume, "resume", false, "continue an import that stopped half-way")
	il.BoolVar(&in.rollback, "rollback", false, "undo an import that stopped half-way (puts a moved-aside directory back)")
	il.BoolVar(&in.check, "check", false, "only verify the export (key, every chunk, checksums); writes nothing; use it for restore drills")
	addImport(cli(imp))
}

// addImport makes `kild import <file.kildx>` restore an instance while keeping
// `kild import compose|env` (cli_data.go registers that parent first: Go runs
// init in file-name order). An argument that names no subcommand runs ours.
func addImport(imp *cobra.Command) {
	for _, c := range root.Commands() {
		if c.Name() != "import" {
			continue
		}
		c.Use, c.Args, c.RunE, c.SilenceErrors = imp.Use, imp.Args, imp.RunE, imp.SilenceErrors
		c.Short = imp.Short + ", or import a Compose or .env file (subcommands)"
		c.Long = imp.Long + "\n\nkild import compose <file> and kild import env <file> import a Compose or .env file into the linked environment instead."
		c.Example = imp.Example
		c.Flags().AddFlagSet(imp.Flags())
		return
	}
	root.AddCommand(imp)
}

// ---- export ----

func exportOffline(ctx context.Context, f exportFlags, pass []byte) error {
	dbPath := filepath.Join(f.dataDir, "kild.db")
	if fi, err := os.Stat(dbPath); err == nil {
		bin, err := binarySchemaVersion(ctx)
		if err != nil {
			return err
		}
		have, err := fileSchemaVersion(ctx, dbPath)
		if err != nil {
			return &cliError{What: "Cannot read " + dbPath, Why: err.Error(), Fix: "Run as the user that owns the data directory (or root).", Code: "db_unreadable", err: err}
		}
		switch {
		case have < bin:
			return &cliError{What: "This kild is newer than the instance's", Why: fmt.Sprintf("Its database is at schema %d and this kild (%s) would upgrade it to %d while exporting.", have, versionString(), bin),
				Fix: "Export with the server's own kild binary, or through the running server (kild export without --data-dir).", Code: "binary_newer"}
		case have > bin:
			return &cliError{What: "This kild is older than the instance's", Why: fmt.Sprintf("Its database is at schema %d; this kild (%s) knows %d.", have, versionString(), bin),
				Fix: "Use the server's own kild binary, or upgrade this one.", Code: "binary_older"}
		}
		if free, err := dr.DiskFree(f.dataDir); err == nil && free >= 0 && free < 2*fi.Size()+64<<20 {
			return &cliError{What: "Not enough free disk space to export", Why: fmt.Sprintf("The export stages a copy of the %s database in %s; %s is free.", humanBytes(fi.Size()), filepath.Join(f.dataDir, "tmp"), humanBytes(free)),
				Fix: "Free some space (df -h " + f.dataDir + ").", Code: "low_disk"}
		}
	}
	st, keys, err := openKeyStore(ctx, f.dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }() // read-only use
	t := stderr
	if !flagJSON {
		t.brand("export")
	}
	inst, err := st.GetInstance(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	out, finish, err := openOut(f.out, dr.FileName(inst.Name, now))
	if err != nil {
		return err
	}
	sp := t.spin("export", "dumping the system database")
	sum, err := dr.Export(ctx, out.w, dr.ExportOptions{Store: st, Keys: dr.Keys{Master: keys.PrimaryKey(), Passphrase: pass}, DataDir: f.dataDir,
		IncludeConfigSecrets: f.cfgSecrets, IncludeComponentState: f.componentsAll, IncludeVolumes: f.volumes, KildVersion: versionString(),
		Now: func() time.Time { return now },
		Progress: func(p dr.Progress) {
			if p.Total > 0 {
				sp.set(fmt.Sprintf("%s %s / %s", p.Phase, humanBytes(p.Done), humanBytes(p.Total)))
			} else {
				sp.set(p.Phase + " " + p.Detail)
			}
		}})
	if ferr := finish(err == nil); err == nil {
		err = ferr
	}
	if err != nil {
		sp.end(gFail, "")
		return drCLI(err)
	}
	sp.end(gOK, "done")
	return exportSummary(out.name, sum.Bytes, sum.SHA256, sum.Header.KeyIDs(), sum.Header.Sizes, sum.Header.SchemaVersion, sum.Header.Redacted, sum.Header.HasPassphrase())
}

type outFile struct {
	w    io.Writer
	name string
}

// openOut opens the output: stdout for "-", else <target>.part, which
// finish(true) renames to the target and finish(false) removes.
func openOut(out, defName string) (*outFile, func(ok bool) error, error) {
	if out == "-" {
		return &outFile{w: os.Stdout, name: "stdout"}, func(bool) error { return nil }, nil
	}
	target := out
	if target == "" {
		target = defName
	}
	part := target + ".part"
	fh, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, nil, &cliError{What: "Cannot write the export file", Why: err.Error(), Fix: "Pass --out with a writable path, or --out - for stdout.", Code: "out_unwritable", err: err}
	}
	return &outFile{w: fh, name: target}, func(ok bool) error {
		err := fh.Sync()
		if cerr := fh.Close(); err == nil {
			err = cerr
		}
		if ok && err == nil {
			err = os.Rename(part, target)
		}
		if !ok || err != nil {
			_ = os.Remove(part) // a partial export must not look usable
		}
		return err
	}, nil
}

func exportSummary(file string, size int64, sum string, keyIDs []string, sz dr.Sizes, schema int64, redacted []string, pass bool) error {
	keyID := ""
	if len(keyIDs) > 0 {
		keyID = keyIDs[0]
	}
	importCmd := dr.ImportCommand(filepath.Base(file), keyID)
	if flagJSON {
		return printJSON(map[string]any{"file": file, "bytes": size, "sha256": sum, "keyId": keyID, "sizes": sz, "schemaVersion": schema,
			"redacted": redacted, "passphrase": pass, "importCommand": importCmd})
	}
	t := stderr
	lines := []string{
		t.paint(rBold, file),
		fmt.Sprintf("%s%s%d tables, %d rows%sschema %d", humanBytes(size), t.dot(), sz.Tables, sz.Rows, t.dot(), schema),
		"sha256 " + sum,
		"opens with master key " + keyID + map[bool]string{true: " or the passphrase", false: ""}[pass],
	}
	if len(redacted) > 0 {
		lines = append(lines, t.paint(rYellow, "left out of instance.yaml: "+strings.Join(redacted, ", ")))
	}
	t.blank()
	t.panel("Exported", lines)
	t.blank()
	t.step("next", gInfo, "Copy it off this host (3-2-1: three copies, two media, one off-site), and keep the recovery key kild-recovery-key-"+keyID+".txt apart from it. To restore on a fresh host:")
	t.printf("%s   %s\n", t.label(""), t.paint(rAccent, importCmd))
	t.step("", gNone, t.paint(rDim, "Rehearse it: kild import "+filepath.Base(file)+" --check --recovery-key-file … verifies the file without writing anything."))
	return nil
}

func exportOnline(cmd *cobra.Command, f exportFlags, pass []byte) error {
	ctx := cmd.Context()
	if f.componentsAll {
		return &cliError{What: "--include-component-state works offline only", Why: "Server-side exports follow the backup.instance.include_component_state setting.",
			Fix: "Set it, or export offline:", Cmd: "kild config set backup.instance.include_component_state true", Code: "usage"}
	}
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	t := stderr
	if !flagJSON {
		t.brand("export")
	}
	var v dr.ExportView
	if err := c.do(ctx, http.MethodPost, "/v1/instance/exports", nil, dr.CreateExport{IncludeVolumes: f.volumes, IncludeConfigSecrets: f.cfgSecrets, Passphrase: string(pass)}, &v); err != nil {
		return err
	}
	sp := t.spin("export", "queued on "+c.base.Host)
	for v.State == dr.StateQueued || v.State == dr.StateRunning {
		select {
		case <-ctx.Done():
			sp.end(gWarn, "stopped waiting; the server keeps exporting ("+v.ID+")")
			return ctx.Err()
		case <-time.After(f.poll):
		}
		if err := c.do(ctx, http.MethodGet, "/v1/instance/exports/"+url.PathEscape(v.ID), nil, nil, &v); err != nil {
			sp.end(gFail, "")
			return err
		}
		if v.Progress != nil {
			sp.set(v.Progress.Phase + " " + v.Progress.Detail)
		}
	}
	if v.State == dr.StateFailed {
		sp.end(gFail, "")
		if v.Error != nil {
			return drCLI(v.Error)
		}
		return &cliError{What: "The export failed", Code: "export_failed"}
	}
	sp.end(gOK, "made on the server"+t.dot()+humanBytes(v.SizeBytes))
	target := f.out
	if target == "" {
		target = v.FileName
	}
	dl := t.spin("fetch", "downloading "+v.FileName)
	if err := download(ctx, c, "/v1/instance/exports/"+url.PathEscape(v.ID)+"/download", target, v.SHA256, v.SizeBytes, func(done int64) {
		dl.set(fmt.Sprintf("downloading %s / %s", humanBytes(done), humanBytes(v.SizeBytes)))
	}); err != nil {
		dl.end(gFail, "")
		return err
	}
	dl.end(gOK, "downloaded and checked")
	sz := dr.Sizes{}
	if v.Sizes != nil {
		sz = *v.Sizes
	}
	return exportSummary(target, v.SizeBytes, v.SHA256, []string{v.KeyID}, sz, v.SchemaVersion, v.Redacted, v.HasPassphrase)
}

// download fetches path into target (or stdout for "-"), resuming with Range
// after a dropped connection, and checks the SHA-256.
func download(ctx context.Context, c *apiClient, path, target, want string, size int64, progress func(int64)) error {
	if target == "-" {
		res, err := c.stream(ctx, path, nil, "application/octet-stream")
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }() // read to the end
		h := sha256.New()
		if _, err := io.Copy(io.MultiWriter(os.Stdout, h), res.Body); err != nil {
			return err
		}
		return checkSum(hex.EncodeToString(h.Sum(nil)), want, "stdout")
	}
	part := target + ".part"
	fh, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return &cliError{What: "Cannot write " + part, Why: err.Error(), Fix: "Pass --out with a writable path.", Code: "out_unwritable", err: err}
	}
	h := sha256.New()
	var done int64
	var lastErr error
	for attempt := 0; attempt < 5 && done < size; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		req, err := c.newRequest(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			lastErr = err
			break
		}
		if done > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", done))
		}
		res, err := c.hc.Do(req)
		if err != nil {
			lastErr = c.transportErr(err)
			continue
		}
		if res.StatusCode >= 400 {
			lastErr = c.problemErr(res)
			_ = res.Body.Close() // error already read
			break
		}
		if done > 0 && res.StatusCode != http.StatusPartialContent { // the server ignored Range: start over
			done = 0
			h.Reset()
			_, _ = fh.Seek(0, io.SeekStart)
			_ = fh.Truncate(0)
		}
		_, err = io.Copy(io.MultiWriter(fh, h, progressWriter(func(k int) { done += int64(k); progress(done) })), res.Body)
		_ = res.Body.Close() // fully read or failed
		lastErr = err
		if errors.Is(ctx.Err(), context.Canceled) {
			break
		}
	}
	err = fh.Close()
	if lastErr == nil && done < size {
		lastErr = fmt.Errorf("download stopped at %d of %d bytes", done, size)
	}
	if lastErr == nil {
		lastErr = err
	}
	if lastErr == nil {
		lastErr = checkSum(hex.EncodeToString(h.Sum(nil)), want, target)
	}
	if lastErr == nil {
		lastErr = os.Rename(part, target)
	}
	if lastErr != nil {
		_ = os.Remove(part) // never leave a partial export that looks usable
	}
	return lastErr
}

type progressWriter func(int)

func (p progressWriter) Write(b []byte) (int, error) { p(len(b)); return len(b), nil }

func checkSum(got, want, where string) error {
	if want != "" && got != want {
		return &cliError{What: "The downloaded export is damaged", Why: "Its sha256 is " + got + ", the server's is " + want + ".",
			Fix: "Download it again (" + where + " was removed).", Code: "checksum_mismatch"}
	}
	return nil
}

// ---- import ----

type importFlags struct {
	file, dataDir, keyFile, code, passFile, engine, storeURL string
	force, resume, rollback, check                           bool
}

// masterFrom reads the master key from --recovery-key-file, --recovery-code or KILD_MASTER_KEY.
func masterFrom(in importFlags) ([]byte, error) {
	parse := func(v, where string) ([]byte, error) {
		k, err := secrets.ParseKey(v)
		if err != nil {
			return nil, &cliError{What: "The recovery key in " + where + " is not valid", Why: "It must be the 13 groups of 4 characters from the recovery key file, or base64 of 32 bytes.",
				Fix: "Copy it again from kild-recovery-key-<id>.txt (dashes and case do not matter).", Code: "bad_recovery_key", err: err}
		}
		return k, nil
	}
	switch {
	case in.keyFile != "":
		raw, err := os.ReadFile(in.keyFile)
		if err != nil {
			return nil, &cliError{What: "Cannot read the recovery key file", Why: err.Error(), Fix: "Pass the kild-recovery-key-<id>.txt saved at setup.", Code: "recovery_file", err: err}
		}
		if k, err := parse(string(raw), in.keyFile); err == nil {
			return k, nil
		}
		for _, line := range strings.Split(string(raw), "\n") { // the recovery file: the code sits on its own indented line
			// Only code- or base64-length lines: parseKey also takes any 32-byte string as a raw key,
			// and "Saved at:   <RFC 3339 UTC>" is always exactly 32 bytes.
			if k, err := parse(line, in.keyFile); err == nil && len(strings.TrimSpace(line)) >= 43 {
				return k, nil
			}
		}
		return parse("", in.keyFile)
	case in.code != "":
		return parse(in.code, "--recovery-code")
	case os.Getenv(secrets.EnvMasterKey) != "":
		return parse(os.Getenv(secrets.EnvMasterKey), secrets.EnvMasterKey)
	}
	return nil, nil
}

func runImport(ctx context.Context, in importFlags) error {
	if in.storeURL == "" {
		in.storeURL = os.Getenv("KILD_STORE_URL")
	}
	if in.file == "" && !in.rollback {
		return &cliError{What: "Which export?", Why: "kild import needs the .kildx file.", Cmd: "kild import <file.kildx> --data-dir /var/lib/kild --recovery-key-file kild-recovery-key-<id>.txt", Code: "usage"}
	}
	if in.engine != "sqlite" && in.storeURL == "" && !in.rollback && !in.check {
		return &cliError{What: "--engine " + in.engine + " needs --store-url", Why: "Kild has to know which database to load the export into.",
			Fix: "Pass the URL of an empty database, e.g.:", Cmd: "--store-url postgres://kild:PASSWORD@HOST:5432/kild", Code: "usage"}
	}
	if in.dataDir != "" {
		abs, err := filepath.Abs(in.dataDir)
		if err == nil {
			in.dataDir = abs
		}
	}
	master, err := masterFrom(in)
	if err != nil {
		return err
	}
	pass, err := readPassphraseFileLoose(in.passFile)
	if err != nil {
		return err
	}
	if master == nil && pass == nil && !in.rollback {
		return &cliError{What: "No key to open the export", Why: "Exports are encrypted for the instance master key.",
			Fix: "Pass the recovery key saved at setup (or downloaded from Settings › Security on the old server):", Cmd: "--recovery-key-file kild-recovery-key-<id>.txt", Code: "no_key"}
	}
	if in.force && in.dataDir != "" && !in.resume && !in.rollback && !in.check {
		if _, err := os.Stat(filepath.Join(in.dataDir, "kild.db")); err == nil || hasEntries(filepath.Join(in.dataDir, "keys")) {
			name := filepath.Base(in.dataDir)
			if interactive() {
				var typed string
				if err := ask("force", "This moves "+in.dataDir+" aside. Type "+name+" to confirm", name, &typed, false, func(s string) error {
					if s != name {
						return fmt.Errorf("type %s exactly", name)
					}
					return nil
				}); err != nil {
					return err
				}
			} else if !flagYes {
				return needInput("Confirmation to move "+in.dataDir+" aside", "kild import … --force --yes")
			}
		}
	}
	schema, err := binarySchemaVersion(ctx)
	if err != nil {
		return err
	}
	t := stderr
	if !flagJSON {
		t.brand("import")
	}
	var sp *spinner
	prev := ""
	labels := map[string]string{dr.StepExtract: "decrypted and checked every file", dr.StepKey: "wrote the master key", dr.StepConfig: "wrote instance.yaml",
		dr.StepDB: "loaded the database into " + in.engine, dr.StepSecrets: "every secret opens", dr.StepComponents: "restored component state", dr.StepFinish: "cleaned up"}
	res, err := dr.Import(ctx, dr.ImportOptions{Archive: in.file, DataDir: in.dataDir, Keys: dr.Keys{Master: master, Passphrase: pass}, Engine: in.engine, StoreURL: in.storeURL,
		OpenStore: openTargetStore, Force: in.force, Resume: in.resume, Rollback: in.rollback, Check: in.check, SchemaVersion: schema, KildVersion: versionString(),
		Progress: func(p dr.Progress) {
			if sp != nil {
				sp.end(gOK, labels[prev])
			}
			prev, sp = p.Phase, t.spin(p.Phase, "…")
		}})
	if sp != nil {
		if err != nil {
			sp.end(gFail, "")
		} else {
			sp.end(gOK, labels[prev])
		}
	}
	if err != nil {
		return drCLI(err)
	}
	if flagJSON {
		return printJSON(res)
	}
	switch {
	case res.RolledBack:
		msg := "Rolled back: the files this import wrote are removed."
		if res.Journal.MovedAside != "" {
			msg += " " + res.Journal.MovedAside + " is back at " + in.dataDir + "."
		}
		t.step("done", gOK, msg)
		return nil
	case res.Checked:
		h := res.Header
		t.step("check", gOK, fmt.Sprintf("The export is intact and this key opens it: %d files, %d tables, %d rows, schema %d, from %q (%s), kild %s.",
			res.Files, h.Sizes.Tables, h.Sizes.Rows, h.SchemaVersion, h.InstanceName, h.Created.Format(time.RFC3339), h.KildVersion))
		return nil
	case res.AlreadyDone:
		t.step("done", gOK, "Already imported on "+res.Journal.FinishedAt.Format(time.RFC3339)+"; nothing to do.")
	}
	importNext(in, res)
	return nil
}

func hasEntries(dir string) bool {
	e, _ := os.ReadDir(dir)
	return len(e) > 0
}

// readPassphraseFileLoose reads an import passphrase (no length rule: it was set at export).
func readPassphraseFileLoose(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, &cliError{What: "Cannot read the passphrase file", Why: err.Error(), Code: "passphrase_file", err: err}
	}
	return []byte(strings.TrimRight(strings.SplitN(string(raw), "\n", 2)[0], "\r")), nil
}

func importNext(in importFlags, res *dr.ImportResult) {
	t := stderr
	h := res.Header
	start := initsys.Host().Hint("start", "kild")
	if !isServiceDir(in.dataDir) {
		start = "kild server --data " + in.dataDir
	}
	lines := []string{
		t.paint(rBold, fmt.Sprintf("%q restored into %s", h.InstanceName, in.dataDir)),
		fmt.Sprintf("exported %s by kild %s%s%d tables, %d rows", h.Created.Format(time.RFC3339), h.KildVersion, t.dot(), h.Sizes.Tables, h.Sizes.Rows),
	}
	if res.Journal != nil && res.Journal.MovedAside != "" {
		lines = append(lines, "the previous data directory is at "+res.Journal.MovedAside)
	}
	t.blank()
	t.panel("Imported", lines)
	t.blank()
	rows := [][2]string{{start, "start the server"}, {"sign in", "with the old instance's accounts and passwords"}}
	t.panel("Next", t.cmdRows(rows))
	t.step("", gInfo, "Services come back from their last successful deployment once the node agent is connected (kild status shows it); nothing is rebuilt.")
	if !hasPart(h, dr.PartVolumes) {
		t.step("", gWarn, "Volume data is not in this export: restore volumes from their backups (kild backup list, then kild backup restore <id>).")
	}
	if len(h.Redacted) > 0 {
		t.step("", gWarn, "Set these secret settings again in "+filepath.Join(in.dataDir, "instance.yaml")+" (left out of the export): "+strings.Join(h.Redacted, ", "))
	}
	if in.engine != "sqlite" {
		t.step("", gInfo, "instance.yaml now sets store.engine: "+in.engine+" and store.url, so the server opens that database.")
	}
}

func hasPart(h *dr.Header, part string) bool {
	for _, p := range h.Includes {
		if p == part {
			return true
		}
	}
	return false
}

// isServiceDir: dir is the data directory of the kild service installed here
// (any init system), so "start the service" is the next step.
func isServiceDir(dir string) bool {
	if _, ok := initsys.MarkerFor(dir); ok {
		return true
	}
	_, err := os.Stat("/etc/systemd/system/kild.service") // installs older than the marker
	return err == nil && dir == "/var/lib/kild"
}

// openTargetStore opens the import target by store.engine (instance.yaml and --engine).
// The same opener as the server's, so every engine works and store.url is read
// unmasked (StringSetting.Get only says whether a secret setting is set).
func openTargetStore(ctx context.Context, dataDir string, cfg *config.Resolver, keys secrets.Sealer) (*sqlite.Store, error) {
	return openConfiguredStore(ctx, dataDir, cfg, keys)
}
