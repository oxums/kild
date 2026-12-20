//go:build !usercli

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	_ "modernc.org/sqlite" // the probe below opens the file directly

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dr/dbfile"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/mysql"
	"github.com/lu2000luk/kild/core/store/postgres"
	"github.com/lu2000luk/kild/core/store/sqlite"

	"github.com/lu2000luk/kild/core/initsys"
)

// openConfiguredStore opens the system database store.engine names: SQLite in
// <dataDir>/kild.db, or Postgres / MariaDB at store.url. cfg holds the
// bootstrap settings (instance.yaml and KILD_*).
func openConfiguredStore(ctx context.Context, dataDir string, cfg *config.Resolver, keys secrets.Sealer) (*sqlite.Store, error) {
	c := config.Instance
	switch engine := sqlite.SetEngine.Get(cfg, c); engine {
	case "postgres":
		return postgres.Open(ctx, postgres.Options{URL: sqlite.SetURL.Reveal(cfg, c), Config: cfg, Secrets: keys})
	case "mariadb":
		return mysql.Open(ctx, mysql.Options{URL: sqlite.SetURL.Reveal(cfg, c), Config: cfg, Secrets: keys})
	default:
		return sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dataDir, "kild.db"), Config: cfg, Secrets: keys})
	}
}

// bootConfig reads <dataDir>/instance.yaml (missing is fine) into a bootstrap resolver.
func bootConfig(dataDir string) (*config.Resolver, error) {
	file, err := loadFile(filepath.Join(dataDir, "instance.yaml"))
	if err != nil {
		return nil, err
	}
	return config.NewResolver(nil, file), nil
}

// sqliteInUse reports whether another process (a running server) has the
// SQLite database open: an exclusive-mode write cannot start while any other
// connection holds the WAL index.
func sqliteInUse(path string) bool {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(0)&_pragma=locking_mode(EXCLUSIVE)")
	if err != nil {
		return false
	}
	defer func() { _ = db.Close() }() // a probe
	_, err = db.Exec(`BEGIN IMMEDIATE; SELECT 1 FROM sqlite_schema LIMIT 1; COMMIT;`)
	return err != nil && strings.Contains(err.Error(), "locked")
}

func refuseRunning(dataDir string, cfg *config.Resolver, what string) error {
	if sqlite.SetEngine.Get(cfg, config.Instance) != "sqlite" {
		return nil // a server elsewhere cannot be seen from here; the copy reads one snapshot either way
	}
	p := filepath.Join(dataDir, "kild.db")
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no Kild database at %s: pass --data (or KILD_DATA_DIR) pointing at the server's data directory", p)
	}
	if sqliteInUse(p) {
		return fmt.Errorf("%s is in use by a running Kild server, and %s needs it stopped so no write is lost: stop it (%s, or Ctrl-C in its terminal) and run this again", p, what, initsys.Host().Hint("stop", "kild"))
	}
	return nil
}

func init() {
	var dataDir string
	cmd := &cobra.Command{
		Use:     "store",
		Aliases: []string{"sysdb"},
		Short:   "Export, import or move Kild's own system database (SQLite, Postgres, MariaDB)",
		Long: `Moves Kild's own database (users, projects, deployments, settings…) between
engines and into engine-neutral files (one NDJSON file per table plus
manifest.json). Sealed secrets stay encrypted: keep the master key
(<data>/keys/master.key or KILD_MASTER_KEY) with any export.

The engine and URL come from <data>/instance.yaml or KILD_STORE_ENGINE and
KILD_STORE_URL, exactly as the server reads them.`,
	}
	cmd.PersistentFlags().StringVar(&dataDir, "data", envOr("KILD_DATA_DIR", defaultDataDir()), "data directory; env KILD_DATA_DIR")

	open := func(ctx context.Context) (*sqlite.Store, *config.Resolver, error) {
		cfg, err := bootConfig(dataDir)
		if err != nil {
			return nil, nil, err
		}
		st, err := openConfiguredStore(ctx, dataDir, cfg, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("open database: %w", err)
		}
		return st, cfg, nil
	}
	summary := func(cmd *cobra.Command, verb string, m *dbfile.Manifest) {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s %d tables, %d rows (schema %d, from %s).\n", verb, len(m.Tables), m.Rows(), m.SchemaVersion, m.Engine)
	}

	export := &cobra.Command{
		Use:   "export <dir>",
		Short: "Write the system database to engine-neutral files in <dir>",
		Long:  "Reads one consistent snapshot, so a running server may keep working meanwhile. <dir> is created; existing dump files in it are replaced.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := bootConfig(dataDir)
			if err != nil {
				return err
			}
			if p := filepath.Join(dataDir, "kild.db"); sqlite.SetEngine.Get(cfg, config.Instance) == "sqlite" {
				if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("no Kild database at %s: pass --data (or KILD_DATA_DIR) pointing at the server's data directory", p)
				}
			}
			st, _, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			m, err := dbfile.Export(cmd.Context(), st, dbfile.DirWriter(args[0]), versionString())
			if err != nil {
				return err
			}
			summary(cmd, "Exported", m)
			return nil
		},
	}

	imp := &cobra.Command{
		Use:   "import <dir>",
		Short: "Load an export into a new, empty system database",
		Long: `Loads <dir> (made by kild store export or an instance export) into the
configured database in one transaction: either all of it lands or nothing.
The database must be new: a fresh SQLite data directory, or an empty Postgres /
MariaDB database (Kild creates the tables). Checksums are verified first.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := dbfile.ReadManifest(dbfile.DirReader(args[0])); err != nil {
				return err
			}
			cfg, err := bootConfig(dataDir)
			if err != nil {
				return err
			}
			if sqlite.SetEngine.Get(cfg, config.Instance) == "sqlite" {
				if p := filepath.Join(dataDir, "kild.db"); sqliteInUse(p) {
					return fmt.Errorf("%s is in use by a running Kild server: stop it before importing into this data directory", p)
				}
			}
			st, _, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			m, err := dbfile.Import(cmd.Context(), st, dbfile.DirReader(args[0]), dbfile.ImportOptions{Progress: func(table string, rows int64) {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "  %-28s %d rows\n", table, rows)
			}})
			if err != nil {
				return err
			}
			summary(cmd, "Imported", m)
			return nil
		},
	}

	var toEngine, toURL string
	cp := &cobra.Command{
		Use:   "copy --to <sqlite|postgres|mariadb> --url <dsn-or-path>",
		Short: "Copy the system database into another engine (the server must be stopped)",
		Long: `Copies every row of the configured database into a new, empty database on
another engine in one transaction, then prints the settings that switch the
server over. The source is left untouched, so switching back is just
restoring the old settings.

  kild store copy --to postgres --url postgres://kild:PASSWORD@db:5432/kild
  kild store copy --to mariadb  --url mariadb://kild:PASSWORD@db:3306/kild
  kild store copy --to sqlite   --url /var/lib/kild/kild.db`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cfg, err := bootConfig(dataDir)
			if err != nil {
				return err
			}
			if err := refuseRunning(dataDir, cfg, "kild store copy"); err != nil {
				return err
			}
			src, _, err := open(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = src.Close() }()
			if toEngine == src.Engine() && toEngine != "sqlite" && toURL == sqlite.SetURL.Reveal(cfg, config.Instance) {
				return errors.New("--to and --url name the database the server already uses: point --url at a new, empty database")
			}
			var dst *sqlite.Store
			switch toEngine {
			case "postgres":
				dst, err = postgres.Open(ctx, postgres.Options{URL: toURL, Config: cfg})
			case "mariadb":
				dst, err = mysql.Open(ctx, mysql.Options{URL: toURL, Config: cfg})
			case "sqlite":
				if _, serr := os.Stat(toURL); serr == nil {
					return fmt.Errorf("%s already exists: copy into a new file (or move the old one away first)", toURL)
				}
				dst, err = sqlite.Open(ctx, sqlite.Options{Path: toURL, Config: cfg})
			default:
				return fmt.Errorf("--to must be sqlite, postgres or mariadb (got %q)", toEngine)
			}
			if err != nil {
				return fmt.Errorf("open the target database: %w", err)
			}
			defer func() { _ = dst.Close() }()
			if err := copyStore(ctx, src, dst, func(table string, rows int64) {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "  %-28s %d rows\n", table, rows)
			}); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Copied the %s database into %s.\n\nTo switch the server over, set in %s:\n\n", src.Engine(), toEngine, filepath.Join(dataDir, "instance.yaml"))
			if toEngine == "sqlite" {
				_, _ = fmt.Fprintf(out, "    store:\n      engine: sqlite\n\nand move %s to %s.\n", toURL, filepath.Join(dataDir, "kild.db"))
			} else {
				_, _ = fmt.Fprintf(out, "    store:\n      engine: %s\n\nand KILD_STORE_URL to the URL above (keep it out of the file: it holds a password).\n", toEngine)
			}
			_, _ = fmt.Fprintln(out, "\nThen start the server. The old database is untouched; keep it until you are happy.")
			return nil
		},
	}
	cp.Flags().StringVar(&toEngine, "to", "", "target engine: sqlite, postgres or mariadb")
	cp.Flags().StringVar(&toURL, "url", "", "target database URL (postgres://…, mariadb://…) or SQLite file path")
	_ = cp.MarkFlagRequired("to")
	_ = cp.MarkFlagRequired("url")

	cmd.AddCommand(export, imp, cp)
	root.AddCommand(cmd)
}

// copyStore pipes every table of src into the empty dst through a temp dump,
// so the copy is checked (checksums, row counts) exactly like an import.
func copyStore(ctx context.Context, src, dst *sqlite.Store, progress func(string, int64)) error {
	dir, err := os.MkdirTemp("", "kild-store-copy-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }() // scratch files
	if _, err := dbfile.Export(ctx, src, dbfile.DirWriter(dir), versionString()); err != nil {
		return fmt.Errorf("read the source: %w", err)
	}
	if _, err := dbfile.Import(ctx, dst, dbfile.DirReader(dir), dbfile.ImportOptions{Progress: progress}); err != nil {
		return fmt.Errorf("write the target: %w", err)
	}
	return nil
}
