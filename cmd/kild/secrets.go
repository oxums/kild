//go:build !usercli

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// openKeyStore opens an existing data directory's database with its master
// keys, for the offline secrets commands. It never generates a master key.
func openKeyStore(ctx context.Context, dataDir string) (*sqlite.Store, *secrets.Keyring, error) {
	dbPath := filepath.Join(dataDir, "kild.db")
	boot, err := bootConfig(dataDir)
	if err != nil {
		return nil, nil, err
	}
	if _, err := os.Stat(dbPath); errors.Is(err, fs.ErrNotExist) && sqlite.SetEngine.Get(boot, config.Instance) == "sqlite" {
		return nil, nil, fmt.Errorf("no Kild database at %s: pass --data (or KILD_DATA_DIR) pointing at the server's data directory", dbPath)
	}
	if os.Getenv(secrets.EnvMasterKey) == "" && os.Getenv("CREDENTIALS_DIRECTORY") == "" {
		if _, err := os.Stat(filepath.Join(dataDir, filepath.FromSlash(secrets.KeyFile))); errors.Is(err, fs.ErrNotExist) {
			return nil, nil, fmt.Errorf("no master key at %s and %s is not set", filepath.Join(dataDir, secrets.KeyFile), secrets.EnvMasterKey)
		}
	}
	master, _, _, err := secrets.LoadMasterKey(dataDir, nil)
	if err != nil {
		return nil, nil, err
	}
	prev, err := secrets.LoadPreviousKeys(dataDir)
	if err != nil {
		return nil, nil, err
	}
	keys, err := secrets.New(master, prev...)
	if err != nil {
		return nil, nil, err
	}
	st, err := openConfiguredStore(ctx, dataDir, boot, keys)
	if err != nil {
		return nil, nil, fmt.Errorf("open database: %w", err)
	}
	if err := keys.Verify(ctx, st); err != nil {
		_ = st.Close() // the error below is the one to report
		return nil, nil, fmt.Errorf("%w: wrong master key?", err)
	}
	if err := finishKeyRotation(ctx, dataDir, st, keys, newLogger("warn")); err != nil {
		_ = st.Close() // the error below is the one to report
		return nil, nil, err
	}
	return st, keys, nil
}

// storeTxer adapts the store's transactions for secrets.Rotate.
func storeTxer(st store.Store) secrets.Txer {
	return func(ctx context.Context, fn func(secrets.KeyStore) error) error {
		return st.Tx(ctx, func(tx store.Tx) error { return fn(tx) })
	}
}

func init() {
	var dataDir string
	cmd := &cobra.Command{
		Use:   "secrets",
		Short: "Manage the master key that encrypts stored secrets",
	}
	cmd.PersistentFlags().StringVar(&dataDir, "data", envOr("KILD_DATA_DIR", defaultDataDir()), "data directory; env KILD_DATA_DIR")

	var forget bool
	rotate := &cobra.Command{
		Use:   "rotate",
		Short: "Replace the master key and rewrap every data key",
		Long: `Generates a new master key, rewraps every project's and the instance's data key
under it in one transaction, and installs it as <data>/keys/master.key. Stored
values are not re-encrypted (envelope encryption), so this is fast.

The old key is kept in <data>/keys/previous/<timestamp>.key, so backups of the
database taken before the rotation still open. Once you no longer need them,
run with --forget-previous to delete the old keys that no data key uses.

Prints the new recovery code: save it, the old one stops working. A running
server picks the change up on its next restart; the dashboard (Settings ›
Security) rotates without a restart.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			st, keys, err := openKeyStore(ctx, dataDir)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			out := cmd.OutOrStdout()
			if forget {
				removed, kept, err := secrets.ForgetPrevious(ctx, dataDir, st)
				for _, p := range removed {
					_, _ = fmt.Fprintln(out, "removed", p) // report only; the deletion already happened
				}
				for _, p := range kept {
					_, _ = fmt.Fprintln(out, "kept (still wraps a data key)", p)
				}
				if err == nil && len(removed)+len(kept) == 0 {
					_, _ = fmt.Fprintln(out, "no previous master keys")
				}
				return err
			}
			res, err := secrets.Rotate(ctx, dataDir, keys, storeTxer(st), time.Now())
			if err != nil {
				return err
			}
			// The new recovery code must reach the user: a failed write is an error.
			_, err = fmt.Fprintf(out, "Rotated the master key %s → %s (%d data keys rewrapped).\nThe old key is kept in %s.\n\n"+
				"New recovery code (save it now; the old one no longer works):\n\n    %s\n\n"+
				"Restart a running server so it uses the new key.\n",
				res.OldKeyID, res.NewKeyID, res.Rewrapped, res.Previous, secrets.RecoveryCode(res.NewKey))
			return err
		},
	}
	rotate.Flags().BoolVar(&forget, "forget-previous", false, "instead of rotating, delete old master keys in keys/previous that no data key uses")

	recovery := &cobra.Command{
		Use:   "recovery-key",
		Short: "Print the master key as a recovery code",
		Long:  "Prints the recovery code of the master key in use. Anyone with it and a copy of the database can read every stored secret.",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, keys, err := openKeyStore(cmd.Context(), dataDir)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			_, err = fmt.Fprintln(cmd.OutOrStdout(), secrets.RecoveryCode(keys.PrimaryKey()))
			return err
		},
	}
	cmd.AddCommand(rotate, recovery)
	root.AddCommand(cmd)
}
