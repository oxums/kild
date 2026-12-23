package api

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// RecoveryKeyView is the master key's recovery copy (docs/11-platform-core.md,
// "Secrets at rest": losing the master key loses every secret).
type RecoveryKeyView struct {
	Code     string    `json:"code" doc:"The master key as a recovery code (13 groups of 4). Accepted as is by keys/master.key and KILD_MASTER_KEY."`
	KeyID    string    `json:"keyId" doc:"Public fingerprint of the master key."`
	FileName string    `json:"fileName" doc:"Suggested name for the downloaded copy."`
	Text     string    `json:"text" doc:"The recovery file: the code with instructions."`
	At       time.Time `json:"at"`
}

// Audit event kinds (instance topic; only admins receive them).
const (
	evRecoveryViewed = "secrets.recovery_key.viewed"
	evRecoverySaved  = "secrets.recovery_key.saved"
	evKeyRotated     = "secrets.master_key.rotated"
)

func (s *Server) recoveryView(key []byte) RecoveryKeyView {
	now := time.Now().UTC()
	name := "Kild"
	if in, err := s.st.GetInstance(context.Background()); err == nil && in.Name != "" {
		name = in.Name
	}
	return RecoveryKeyView{Code: secrets.RecoveryCode(key), KeyID: secrets.MasterKeyID(key), At: now,
		FileName: "kild-recovery-key-" + secrets.MasterKeyID(key) + ".txt", Text: secrets.RecoveryFile(key, name, now)}
}

// owner returns the caller if they are the instance owner and the keyring is loaded.
func (s *Server) owner(ctx context.Context) (*auth.Principal, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	if p.User.Role != domain.InstanceOwner {
		return nil, problem(http.StatusForbidden, "owner_only", "Only the owner can do this", "The master key is shown to the instance owner only.")
	}
	if err := tokenMay(p, authz.Manage); err != nil {
		return nil, err
	}
	if s.keys == nil {
		return nil, problem(http.StatusServiceUnavailable, "unavailable", "Master key not loaded", "This server runs without a master keyring.")
	}
	return p, nil
}

// audit records a security-relevant action in the event log (instance topic).
func (s *Server) audit(ctx context.Context, p *auth.Principal, kind string, extra map[string]any) error {
	body := map[string]any{"userId": p.User.ID, "userName": p.User.Name, "ip": s.Auth.MetaOf(requestFrom(ctx)).IP}
	for k, v := range extra {
		body[k] = v
	}
	ctx = store.WithActor(ctx, p.User.ID)
	return s.st.Tx(ctx, func(tx store.Tx) error {
		return tx.Emit(store.NewEvent(ctx, domain.TopicInstance, kind, p.User.ID, body))
	})
}

func (s *Server) registerSecrets() {
	tags := []string{"Security"}
	type keyOut struct{ Body RecoveryKeyView }

	huma.Register(s.api, huma.Operation{OperationID: "get-setup-recovery-key", Method: http.MethodGet, Path: "/v1/setup/recovery-key", Tags: tags,
		Summary: "The recovery key, during setup (owner)",
		Description: "Shown by the setup wizard right after the owner account is made, until the owner confirms saving it (POST /v1/setup/recovery-key/saved). " +
			"After that, use POST /v1/admin/secrets/recovery-key with the password. Each read is recorded in the event log (" + evRecoveryViewed + ")."},
		func(ctx context.Context, _ *empty) (*keyOut, error) {
			p, err := s.owner(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			in, err := s.st.GetInstance(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.RecoveryKeySavedAt != nil {
				return nil, problem(http.StatusConflict, "recovery_key_saved", "Already saved",
					"You confirmed saving the recovery key. Download it again from Settings › Security (your password is asked).")
			}
			if err := s.audit(ctx, p, evRecoveryViewed, map[string]any{"via": "setup"}); err != nil {
				return nil, s.fail(err)
			}
			return &keyOut{s.recoveryView(s.keys.PrimaryKey())}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "confirm-recovery-key-saved", Method: http.MethodPost, Path: "/v1/setup/recovery-key/saved", Tags: tags,
		Summary: "Confirm the recovery key is saved (owner)", Description: "Ends the setup step. The dashboard asks the owner until this is called.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, _ *empty) (*empty, error) {
			p, err := s.owner(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			err = s.st.Tx(store.WithActor(ctx, p.User.ID), func(tx store.Tx) error {
				in, err := tx.GetInstance(ctx)
				if err != nil || in.RecoveryKeySavedAt != nil {
					return err
				}
				now := time.Now().UTC()
				in.RecoveryKeySavedAt = &now
				return tx.UpdateInstance(ctx, in)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.audit(ctx, p, evRecoverySaved, map[string]any{"keyId": s.keys.PrimaryID()}))
		})

	type passwordIn struct {
		Body struct {
			Password string `json:"password" minLength:"1" doc:"Your current password, to confirm it is you."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "reveal-recovery-key", Method: http.MethodPost, Path: "/v1/admin/secrets/recovery-key", Tags: tags,
		Summary:     "Download the recovery key again (owner)",
		Description: "Needs the owner's password. Wrong passwords are rate limited like sign-ins. Recorded in the event log (" + evRecoveryViewed + ")."},
		func(ctx context.Context, in *passwordIn) (*keyOut, error) {
			p, err := s.owner(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Auth.Reauthenticate(ctx, p.User, in.Body.Password); err != nil {
				return nil, s.fail(err)
			}
			if err := s.audit(ctx, p, evRecoveryViewed, map[string]any{"via": "settings"}); err != nil {
				return nil, s.fail(err)
			}
			return &keyOut{s.recoveryView(s.keys.PrimaryKey())}, nil
		})

	type rotateIn struct {
		Body struct {
			Password string `json:"password" minLength:"1" doc:"Your current password."`
			Confirm  bool   `json:"confirm,omitempty" doc:"Must be true: the old recovery key stops working."`
		}
	}
	type rotateOut struct {
		Body struct {
			RecoveryKeyView
			OldKeyID  string `json:"oldKeyId"`
			Rewrapped int    `json:"rewrapped" doc:"Data keys rewrapped under the new master key."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "rotate-master-key", Method: http.MethodPost, Path: "/v1/admin/secrets/rotate", Tags: tags,
		Summary: "Rotate the master key (owner)",
		Description: "Generates a new master key and rewraps every data key under it in one transaction, without a restart. " +
			"The old key is kept in keys/previous/ (delete it with `kild secrets rotate --forget-previous`). Returns the new recovery key: save it, the old one stops working. " +
			"Only a key file can be rotated, not KILD_MASTER_KEY or a systemd credential. Needs the password and confirm: true. Recorded in the event log (" + evKeyRotated + ")."},
		func(ctx context.Context, in *rotateIn) (*rotateOut, error) {
			p, err := s.owner(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Body.Confirm {
				return nil, confirmRequired("Rotating the master key (the old recovery key stops working)", `"confirm": true`)
			}
			if err := s.Auth.Reauthenticate(ctx, p.User, in.Body.Password); err != nil {
				return nil, s.fail(err)
			}
			s.keyMu.Lock()
			defer s.keyMu.Unlock()
			res, err := secrets.Rotate(ctx, s.dataDir, s.keys, func(ctx context.Context, fn func(secrets.KeyStore) error) error {
				return s.st.Tx(ctx, func(tx store.Tx) error { return fn(tx) })
			}, time.Now())
			if err != nil {
				return nil, problem(http.StatusConflict, "rotate_failed", "Could not rotate the master key", err.Error())
			}
			if err := s.audit(ctx, p, evKeyRotated, map[string]any{"oldKeyId": res.OldKeyID, "newKeyId": res.NewKeyID, "rewrapped": res.Rewrapped}); err != nil {
				return nil, s.fail(err)
			}
			out := &rotateOut{}
			out.Body.RecoveryKeyView, out.Body.OldKeyID, out.Body.Rewrapped = s.recoveryView(res.NewKey), res.OldKeyID, res.Rewrapped
			return out, nil
		})
}

// recoveryPending reports whether the owner still has to confirm saving the recovery key.
func (s *Server) recoveryPending(ctx context.Context, p *auth.Principal) bool {
	if s.keys == nil || p.User.Role != domain.InstanceOwner {
		return false
	}
	in, err := s.st.GetInstance(ctx)
	return err == nil && in.RecoveryKeySavedAt == nil
}
