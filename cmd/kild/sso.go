//go:build !usercli

package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/sso"
)

// `kild sso unlock`: the break-glass path when SSO-only is on and the
// identity provider is down. Access to the server's data directory is the
// root of trust, so it needs no session.
func init() {
	var dataDir string
	cmd := &cobra.Command{Use: "sso", Short: "Single sign-on emergency tools (run on the server host)"}
	cmd.PersistentFlags().StringVar(&dataDir, "data", envOr("KILD_DATA_DIR", defaultDataDir()), "data directory; env KILD_DATA_DIR")
	cmd.AddCommand(&cobra.Command{
		Use:   "unlock",
		Short: "Turn SSO-only off so password sign-in works again",
		Long: `Turns the instance's "SSO only" sign-in policy off, directly in the database.
Use it when the identity provider is down and nobody can sign in. The owner can
also still sign in with their password while SSO-only is on (break-glass).

The change is recorded in the audit log as sso.only_disabled by "system". A
running server applies it at the next sign-in; no restart is needed. Turn
SSO-only back on in Team → Single sign-on once the provider works again.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, _, err := openKeyStore(cmd.Context(), dataDir)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			changed, err := sso.Unlock(cmd.Context(), st, nil)
			if err != nil {
				return fmt.Errorf("turn SSO-only off: %w", err)
			}
			msg := "SSO-only was already off: password sign-in works."
			if changed {
				msg = "SSO-only is now off: everyone can sign in with their password again. Turn it back on in Team → Single sign-on."
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), msg)
			return err
		},
	})
	root.AddCommand(cmd)
}
