package dr

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// Files an import keeps in the target data directory while it runs.
const (
	JournalFile = "import.journal.json"
	stagingDir  = "import.staging"
)

// Import steps, in order. Each is idempotent; the journal records the ones done.
const (
	StepExtract    = "extract"    // decrypt and verify the whole archive into a private staging dir
	StepKey        = "key"        // write keys/master.key
	StepConfig     = "config"     // write instance.yaml (with the target engine)
	StepDB         = "db"         // load the database dump into a freshly migrated store
	StepSecrets    = "secrets"    // check every data key opens with the master key
	StepComponents = "components" // restore component state
	StepFinish     = "finish"     // remove the staging copy
)

var steps = []string{StepExtract, StepKey, StepConfig, StepDB, StepSecrets, StepComponents, StepFinish}

// crashAfter lets tests stop an import right after a step, like a crash would.
var crashAfter func(step string) error

// StoreOpener opens the target store (the engine comes from cfg's store.engine and store.url).
type StoreOpener func(ctx context.Context, dataDir string, cfg *config.Resolver, keys secrets.Sealer) (*sqlite.Store, error)

// OpenSQLite is the default StoreOpener: <dataDir>/kild.db.
func OpenSQLite(ctx context.Context, dataDir string, cfg *config.Resolver, keys secrets.Sealer) (*sqlite.Store, error) {
	return sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dataDir, "kild.db"), Config: cfg, Secrets: keys})
}

// ImportOptions configures Import.
type ImportOptions struct {
	Archive string // path to the .kildx file
	DataDir string // the target data directory
	Keys    Keys   // Master is needed to restore secrets; Passphrase only opens the archive
	// Engine and StoreURL choose the target database ("" keeps SQLite in DataDir).
	Engine, StoreURL string
	OpenStore        StoreOpener // default OpenSQLite; must honour store.engine for other engines
	Config           *config.Resolver
	// Force moves an initialised DataDir aside (to <dir>.before-import-<time>) first.
	Force bool
	// Resume continues a stopped import; Rollback undoes it.
	Resume, Rollback bool
	// Check only verifies the archive (key, every chunk, checksums) and writes nothing.
	Check bool
	// SchemaVersion is the newest database schema this binary knows; 0 skips the early check.
	SchemaVersion int64
	KildVersion   string
	Progress      func(Progress)
	Now           func() time.Time
	FreeSpace     func(dir string) (int64, error) // default DiskFree
	InUse         func(dbPath string) (string, bool)
}

// Journal is <dataDir>/import.journal.json: what an import did, so a stopped
// one can resume or roll back, and a finished one is not repeated.
type Journal struct {
	Archive      string     `json:"archive"`
	InstanceID   string     `json:"instanceId"`
	InstanceName string     `json:"instanceName"`
	ExportedAt   time.Time  `json:"exportedAt"`
	Nonce        string     `json:"nonce"` // identifies the archive
	KeyID        string     `json:"keyId"`
	Engine       string     `json:"engine"`
	StartedAt    time.Time  `json:"startedAt"`
	FinishedAt   *time.Time `json:"finishedAt,omitempty"`
	Done         []string   `json:"done"`
	Started      string     `json:"started,omitempty"` // the step running when it stopped
	MovedAside   string     `json:"movedAside,omitempty"`
	Wrote        []string   `json:"wrote,omitempty"` // paths created, relative to the data dir (rollback removes them)
	Redacted     []string   `json:"redacted,omitempty"`
}

func (j *Journal) done(step string) bool {
	for _, s := range j.Done {
		if s == step {
			return true
		}
	}
	return false
}

// ImportResult says what Import did.
type ImportResult struct {
	Header      *Header  `json:"header"`
	Journal     *Journal `json:"journal,omitempty"`
	AlreadyDone bool     `json:"alreadyDone,omitempty"`
	RolledBack  bool     `json:"rolledBack,omitempty"`
	Checked     bool     `json:"checked,omitempty"`
	Files       int      `json:"files,omitempty"`
}

func (o *ImportOptions) progress(phase, detail string) {
	if o.Progress != nil {
		o.Progress(Progress{Phase: phase, Detail: detail})
	}
}

// Import restores an export into a fresh data directory (see the step list).
// Every refusal is an *Error that says what to do.
func Import(ctx context.Context, o ImportOptions) (*ImportResult, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.OpenStore == nil {
		o.OpenStore = OpenSQLite
	}
	if o.FreeSpace == nil {
		o.FreeSpace = DiskFree
	}
	if o.InUse == nil {
		o.InUse = dbInUse
	}
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Engine == "" {
		o.Engine = "sqlite"
	}
	if o.DataDir == "" && !o.Check {
		return nil, &Error{Code: "no_data_dir", What: "No target data directory", Why: "Import needs to know where the restored instance lives.",
			Fix: "Pass --data-dir, e.g.:", Cmd: "kild import " + o.Archive + " --data-dir /var/lib/kild --recovery-key-file kild-recovery-key.txt"}
	}
	dir := o.DataDir
	jpath := filepath.Join(dir, JournalFile)
	j, err := readJournal(jpath)
	if err != nil {
		return nil, err
	}
	if o.Rollback {
		if j == nil {
			return nil, &Error{Code: "nothing_to_roll_back", What: "There is no import to roll back", Why: "No " + JournalFile + " in " + dir + "."}
		}
		return &ImportResult{Journal: j, RolledBack: true}, rollback(dir, j)
	}

	// Read-only checks first: header, key, schema.
	f, err := os.Open(o.Archive)
	if err != nil {
		return nil, &Error{Code: "no_archive", What: "Cannot open the export", Why: err.Error(), Fix: "Check the path; exports are named kild-export-<instance>-<time>.kildx.", Err: err}
	}
	defer func() { _ = f.Close() }() // read-only
	h, payload, err := OpenArchive(f, o.Keys)
	if err != nil {
		return &ImportResult{Header: h}, err
	}
	res := &ImportResult{Header: h}
	if o.SchemaVersion > 0 && h.SchemaVersion > o.SchemaVersion {
		return res, &Error{Code: "newer_schema", What: "This export is newer than this kild",
			Why: fmt.Sprintf("It was made by kild %s with database schema %d; this kild (%s) knows schema %d at most.", h.KildVersion, h.SchemaVersion, o.KildVersion, o.SchemaVersion),
			Fix: "Install kild " + h.KildVersion + " or newer on this host, then run the import again:", Cmd: upgradeCmd(h.KildVersion)}
	}
	if o.Check {
		n, err := extract(payload, "")
		res.Checked, res.Files = err == nil, n
		return res, err
	}
	if len(o.Keys.Master) != secrets.KeySize {
		return res, &Error{Code: "no_master_key", What: "The master key is needed to restore secrets",
			Why: "The passphrase opens the export, but the secrets inside are encrypted with the instance master key (" + first(h.KeyIDs()) + "), which no export contains.",
			Fix: "Also pass the recovery key: --recovery-key-file kild-recovery-key-" + first(h.KeyIDs()) + ".txt or --recovery-code \"XXXX-…\" (or KILD_MASTER_KEY)."}
	}
	if id := secrets.MasterKeyID(o.Keys.Master); id != first(h.KeyIDs()) {
		return res, wrongKey(h, Keys{Master: o.Keys.Master})
	}
	nonce := base64.RawURLEncoding.EncodeToString(h.Nonce)

	if j != nil {
		switch {
		case j.FinishedAt != nil && j.Nonce == nonce:
			return &ImportResult{Header: h, Journal: j, AlreadyDone: true}, nil
		case j.FinishedAt != nil:
			return res, &Error{Code: "already_imported", What: dir + " already holds an imported instance",
				Why: fmt.Sprintf("%s was imported there on %s.", j.Archive, j.FinishedAt.Format(time.RFC3339)),
				Fix: "Import into another directory, or replace it with --force (the current one is moved aside)."}
		case j.Nonce != nonce:
			return res, &Error{Code: "other_import", What: "Another import stopped half-way in " + dir,
				Why: "Its journal is for " + j.Archive + ", not this export.",
				Fix: "Finish it with the same file and --resume, or undo it first:", Cmd: "kild import --rollback --data-dir " + dir}
		case !o.Resume:
			return res, &Error{Code: "import_incomplete", What: "A previous import of this export stopped half-way",
				Why: fmt.Sprintf("Steps done: %s; it stopped during %q.", doneList(j), j.Started),
				Fix: "Continue it with --resume (each step is safe to repeat), or undo it with --rollback."}
		}
	} else {
		if err := checkTarget(dir, o); err != nil {
			return res, err
		}
		j = &Journal{Archive: o.Archive, InstanceID: h.InstanceID, InstanceName: h.InstanceName, ExportedAt: h.Created, Nonce: nonce,
			KeyID: first(h.KeyIDs()), Engine: o.Engine, StartedAt: o.Now().UTC(), Redacted: h.Redacted}
		if o.Force {
			if j.MovedAside, err = moveAside(dir, o.Now()); err != nil {
				return res, err
			}
		}
		if err := checkSpace(dir, h, o); err != nil {
			return res, err
		}
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return res, permErr(dir, err)
		}
		if err := writeJournal(jpath, j); err != nil {
			return res, permErr(dir, err)
		}
	}
	res.Journal = j

	stage := filepath.Join(dir, stagingDir)
	for _, step := range steps {
		if j.done(step) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
		j.Started = step
		if err := writeJournal(jpath, j); err != nil {
			return res, err
		}
		o.progress(step, "")
		var err error
		switch step {
		case StepExtract:
			_ = os.RemoveAll(stage) // a half-extracted copy from a stopped run
			if err = os.MkdirAll(stage, 0o700); err == nil {
				res.Files, err = extract(payload, stage)
			}
		case StepKey:
			err = writeMasterKey(dir, o.Keys.Master, j)
		case StepConfig:
			err = restoreConfig(dir, stage, o, j)
		case StepDB:
			err = restoreDB(ctx, dir, stage, o, j)
		case StepSecrets:
			err = verifySecrets(ctx, dir, o)
		case StepComponents:
			err = restoreComponents(dir, stage, j)
		case StepFinish:
			err = os.RemoveAll(stage)
			now := o.Now().UTC()
			j.FinishedAt = &now
		}
		if err != nil {
			_ = writeJournal(jpath, j) // keeps Wrote current for --rollback; the step error is the one to report
			return res, err
		}
		j.Done, j.Started = append(j.Done, step), ""
		if err := writeJournal(jpath, j); err != nil {
			return res, err
		}
		if crashAfter != nil {
			if err := crashAfter(step); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

// checkTarget refuses an initialised data directory unless Force.
func checkTarget(dir string, o ImportOptions) error {
	var found []string
	for _, n := range []string{"kild.db", "keys", "instance.yaml", "components"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
			found = append(found, n)
		}
	}
	if len(found) == 0 {
		return nil
	}
	if pid, busy := o.InUse(filepath.Join(dir, "kild.db")); busy {
		return &Error{Code: "server_running", What: "A Kild server is using " + dir,
			Why: "Process " + pid + " has its database open; replacing it under a running server would corrupt both.",
			Fix: "Stop that server first (or import into another directory):", Cmd: "sudo systemctl stop kild"}
	}
	if !o.Force {
		return &Error{Code: "target_not_empty", What: dir + " already holds a Kild instance",
			Why: "It has " + strings.Join(found, ", ") + ". Import only writes into an empty data directory so nothing is overwritten.",
			Fix: "Import into an empty directory with --data-dir, or add --force to move the existing one aside to " + filepath.Base(dir) + ".before-import-<time> first."}
	}
	return nil
}

func moveAside(dir string, now time.Time) (string, error) {
	to := dir + ".before-import-" + now.UTC().Format("20060102-150405")
	if err := os.Rename(dir, to); err != nil {
		return "", &Error{Code: "move_aside_failed", What: "Could not move the existing data directory aside", Why: err.Error(),
			Fix: "Move it yourself (and keep it until the new instance works):", Cmd: "sudo mv " + dir + " " + to, Err: err}
	}
	return to, nil
}

func checkSpace(dir string, h *Header, o ImportOptions) error {
	need := int64(float64(h.Sizes.Total)*SetSpaceFactor.Get(o.Config, config.Instance)) + 64<<20
	probe := dir
	for {
		if _, err := os.Stat(probe); err == nil {
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	free, err := o.FreeSpace(probe)
	if err != nil || free < 0 || free >= need {
		return nil // unknown free space: the writes themselves will say
	}
	return &Error{Code: "low_disk", What: "Not enough free disk space for the import",
		Why: fmt.Sprintf("The import needs about %s free on the disk holding %s (the export is %s uncompressed); it has %s.", human(need), probe, human(h.Sizes.Total), human(free)),
		Fix: "Free some space (check with `df -h " + probe + "`) or import onto a bigger disk with --data-dir. backup.instance.import_space_factor sets the margin."}
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func permErr(dir string, err error) error {
	if errors.Is(err, fs.ErrPermission) {
		return &Error{Code: "permission_denied", What: "Cannot write to " + dir, Why: err.Error(),
			Fix: "Run the import as the user that owns the data directory, or as root:", Cmd: "sudo kild import …", Err: err}
	}
	return err
}

// extract reads the tar payload to the end into dest ("" only verifies) and
// checks every file against SHA256SUMS. It returns the number of files.
func extract(payload io.Reader, dest string) (int, error) {
	tr := tar.NewReader(payload)
	got := map[string]string{}
	var sums []byte
	for {
		hd, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, asArchiveErr(err)
		}
		if hd.Typeflag != tar.TypeReg || !fs.ValidPath(hd.Name) {
			return 0, errTampered
		}
		if hd.Name == sumsFile {
			if sums, err = io.ReadAll(io.LimitReader(tr, 64<<20)); err != nil {
				return 0, asArchiveErr(err)
			}
			continue
		}
		hs := sha256.New()
		var w io.Writer = hs
		var f *os.File
		if dest != "" {
			p := filepath.Join(dest, filepath.FromSlash(hd.Name))
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				return 0, err
			}
			if f, err = os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err != nil {
				return 0, err
			}
			w = io.MultiWriter(f, hs)
		}
		_, err = io.Copy(w, tr)
		if f != nil {
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			return 0, asArchiveErr(err)
		}
		got[hd.Name] = hex.EncodeToString(hs.Sum(nil))
	}
	if _, err := io.Copy(io.Discard, payload); err != nil { // verifies the final chunk after the tar end marker
		return 0, asArchiveErr(err)
	}
	if sums == nil {
		return 0, errTruncated
	}
	want := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(string(sums)))
	for sc.Scan() {
		sum, name, ok := strings.Cut(sc.Text(), "  ")
		if ok {
			want[name] = sum
		}
	}
	if len(want) != len(got) {
		return 0, errTampered
	}
	for name, sum := range want {
		if got[name] != sum {
			return 0, errTampered
		}
	}
	return len(got), nil
}

func asArchiveErr(err error) error {
	var e *Error
	if errors.As(err, &e) {
		return err
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return errTruncated
	}
	return err
}

func writeMasterKey(dir string, key []byte, j *Journal) error {
	p := filepath.Join(dir, filepath.FromSlash(secrets.KeyFile))
	if _, err := os.Stat(p); err == nil {
		k, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
		if err == nil && secrets.MasterKeyID(k) == secrets.MasterKeyID(key) {
			return nil // written by an earlier run
		}
		return &Error{Code: "other_master_key", What: "A different master key is already in " + p,
			Why: "Import never overwrites a master key: the secrets it protects would be lost.",
			Fix: "Import into an empty data directory, or roll this import back with --rollback and retry with --force."}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return permErr(dir, err)
	}
	j.Wrote = appendOnce(j.Wrote, filepath.ToSlash(secrets.KeyFile))
	return atomicWrite(p, []byte(base64.StdEncoding.EncodeToString(key)+"\n"), 0o600)
}

// restoreConfig writes instance.yaml: the exported one (if any) with the target engine settings.
func restoreConfig(dir, stage string, o ImportOptions, j *Journal) error {
	raw, err := os.ReadFile(filepath.Join(stage, filepath.FromSlash(configEntry)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var m yaml.Node
	if len(raw) > 0 {
		if err := yaml.Unmarshal(raw, &m); err != nil {
			return err
		}
	}
	if o.Engine == "sqlite" && o.StoreURL == "" && !hasStoreSettings(&m) {
		if len(raw) == 0 {
			return nil
		}
	} else {
		raw, err = setStoreSettings(&m, o.Engine, o.StoreURL)
		if err != nil {
			return err
		}
	}
	j.Wrote = appendOnce(j.Wrote, "instance.yaml")
	return atomicWrite(filepath.Join(dir, "instance.yaml"), raw, 0o600)
}

func hasStoreSettings(n *yaml.Node) bool {
	return len(n.Content) > 0 && (findKey(n.Content[0], "store.engine") != nil || findKey(n.Content[0], "store.url") != nil)
}

// findKey finds a scalar under a dotted key, written nested or flat.
func findKey(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i].Value
		if k == key {
			return n.Content[i+1]
		}
		if rest, ok := strings.CutPrefix(key, k+"."); ok {
			if v := findKey(n.Content[i+1], rest); v != nil {
				return v
			}
		}
	}
	return nil
}

// setStoreSettings sets store.engine and store.url (removing the source's values) and marshals.
func setStoreSettings(doc *yaml.Node, engine, url string) ([]byte, error) {
	if len(doc.Content) == 0 {
		doc.Kind = yaml.DocumentNode
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	root := doc.Content[0]
	set := func(key, val string) {
		if v := findKey(root, key); v != nil {
			v.Value, v.Tag, v.Kind = val, "!!str", yaml.ScalarNode
			return
		}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, &yaml.Node{Kind: yaml.ScalarNode, Value: val, Tag: "!!str"})
	}
	set("store.engine", engine)
	if url != "" || findKey(root, "store.url") != nil {
		set("store.url", url)
	}
	return yaml.Marshal(doc)
}

func restoreDB(ctx context.Context, dir, stage string, o ImportOptions, j *Journal) error {
	cfg, err := targetConfig(dir, o)
	if err != nil {
		return err
	}
	if o.Engine == "sqlite" {
		j.Wrote = appendOnce(j.Wrote, "kild.db", "kild.db-wal", "kild.db-shm")
	}
	keys, err := secrets.New(o.Keys.Master)
	if err != nil {
		return err
	}
	st, err := o.OpenStore(ctx, dir, cfg, keys)
	if err != nil {
		return &Error{Code: "store_open_failed", What: "Cannot open the target database", Why: err.Error(),
			Fix: "Check --engine and --store-url (the database must exist, be empty and accept this user), then run the import again with --resume.", Err: err}
	}
	defer func() { _ = st.Close() }() // the import error, if any, is the one to report
	// The load is one transaction, so a stopped run left either nothing or
	// everything: the exported instance's id tells which.
	in, err := st.GetInstance(ctx)
	if err != nil {
		return err
	}
	if in.ID != j.InstanceID {
		if err := loadDB(ctx, st, dirFS(filepath.Join(stage, PartDB))); err != nil {
			return fmt.Errorf("load the database dump: %w", err)
		}
	}
	// The exports listed in the database are files on the old host.
	_, err = st.PruneRecords(ctx, RecordKind, time.Now().Add(24*time.Hour))
	return err
}

// targetConfig is the restored instance.yaml plus the target engine flags.
func targetConfig(dir string, o ImportOptions) (*config.Resolver, error) {
	file := map[string]any{}
	if raw, err := os.ReadFile(filepath.Join(dir, "instance.yaml")); err == nil {
		var m map[string]any
		if err := yaml.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		file = config.Flatten(m)
	}
	file["store.engine"] = o.Engine
	if o.StoreURL != "" {
		file["store.url"] = o.StoreURL
	}
	return config.NewResolver(nil, file), nil
}

func verifySecrets(ctx context.Context, dir string, o ImportOptions) error {
	cfg, err := targetConfig(dir, o)
	if err != nil {
		return err
	}
	keys, err := secrets.New(o.Keys.Master)
	if err != nil {
		return err
	}
	st, err := o.OpenStore(ctx, dir, cfg, keys)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }() // read-only check
	if err := keys.Verify(ctx, st); err != nil {
		return &Error{Code: "secrets_do_not_open", What: "The restored secrets do not open with this master key",
			Why: "Some data keys in the export were wrapped by another master key (" + err.Error() + "). This happens when the export was made during a key rotation.",
			Fix: "Import with the master key that was current when the export was made, or make a new export on the old server.", Err: err}
	}
	return nil
}

// restoreComponents copies components/ from the staging dir into the data dir.
func restoreComponents(dir, stage string, j *Journal) error {
	src := filepath.Join(stage, PartComponents)
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && p == src {
			return filepath.SkipDir
		}
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(stage, p)
		to := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}
		top := filepath.ToSlash(rel)
		if parts := strings.SplitN(top, "/", 3); len(parts) >= 2 {
			j.Wrote = appendOnce(j.Wrote, parts[0]+"/"+parts[1])
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return atomicWrite(to, raw, 0o600)
	})
}

// rollback removes what the import wrote and puts a moved-aside directory back.
func rollback(dir string, j *Journal) error {
	var errs []error
	for _, rel := range j.Wrote {
		if err := os.RemoveAll(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, os.RemoveAll(filepath.Join(dir, stagingDir)))
	_ = os.Remove(filepath.Join(dir, "keys")) // only if empty
	_ = os.Remove(filepath.Join(dir, "components"))
	_ = os.Remove(filepath.Join(dir, "tmp"))
	errs = append(errs, os.Remove(filepath.Join(dir, JournalFile)))
	if j.MovedAside != "" {
		if err := os.Remove(dir); err != nil {
			errs = append(errs, fmt.Errorf("cannot put %s back: %s is not empty (%w)", j.MovedAside, dir, err))
		} else if err := os.Rename(j.MovedAside, dir); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return &Error{Code: "rollback_incomplete", What: "The rollback could not undo everything", Why: err.Error(),
			Fix: "Remove the files listed above by hand; the original directory, if any, is " + j.MovedAside + "."}
	}
	if j.Engine != "sqlite" && (j.done(StepDB) || j.Started == StepDB) {
		return &Error{Code: "rollback_database", What: "Rolled back the files; the " + j.Engine + " database still holds the imported data",
			Why: "Kild does not drop databases it did not create.",
			Fix: "Empty it before importing again, e.g. for Postgres: DROP SCHEMA public CASCADE; CREATE SCHEMA public; for MariaDB: DROP DATABASE kild; CREATE DATABASE kild;"}
	}
	return nil
}

func readJournal(p string) (*Journal, error) {
	raw, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j := &Journal{}
	if err := json.Unmarshal(raw, j); err != nil {
		return nil, &Error{Code: "bad_journal", What: "The import journal is damaged", Why: p + ": " + err.Error(),
			Fix: "Delete " + p + " and the data directory's contents, then import again."}
	}
	return j, nil
}

func writeJournal(p string, j *Journal) error {
	raw, _ := json.MarshalIndent(j, "", "  ")
	return atomicWrite(p, raw, 0o600)
}

// atomicWrite writes via a temp file and rename, so a crash leaves the old file or the new one.
func atomicWrite(p string, b []byte, mode os.FileMode) error {
	tmp := p + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, p)
	}
	if err != nil {
		_ = os.Remove(tmp) // never leave a half-written file behind
	}
	return err
}

func appendOnce(list []string, add ...string) []string {
outer:
	for _, a := range add {
		for _, x := range list {
			if x == a {
				continue outer
			}
		}
		list = append(list, a)
	}
	return list
}

func doneList(j *Journal) string {
	if len(j.Done) == 0 {
		return "none"
	}
	return strings.Join(j.Done, ", ")
}
