package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/s3gw/buckets"
	"github.com/lu2000luk/kild/core/store"
	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
)

// BucketKeyView is an access key, never with its secret.
type BucketKeyView struct {
	ID          string     `json:"id" doc:"Same as accessKeyId."`
	Name        string     `json:"name"`
	AccessKeyID string     `json:"accessKeyId"`
	Permission  string     `json:"permission" enum:"read,readwrite"`
	CreatedAt   time.Time  `json:"createdAt"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	Current     bool       `json:"current" doc:"The key the bucket's ACCESS_KEY_ID variable holds."`
}

// NewBucketKeyView is a key as created: the secret is shown this once.
type NewBucketKeyView struct {
	BucketKeyView
	SecretAccessKey string `json:"secretAccessKey" doc:"Shown once; Kild can't show it again."`
}

func keyView(k *buckets.KeyRecord, current string) BucketKeyView {
	return BucketKeyView{ID: k.AccessKeyID, Name: k.Name, AccessKeyID: k.AccessKeyID, Permission: k.Permission, CreatedAt: k.CreatedAt,
		LastUsedAt: k.LastUsedAt, ExpiresAt: k.ExpiresAt, Current: k.AccessKeyID == current}
}

// stagePatch composes p into the caller's draft of the environment.
func (s *Server) stagePatch(ctx context.Context, tx store.Tx, e *domain.Environment, p domain.Patch) error {
	pr, err := me(ctx)
	if err != nil {
		return err
	}
	cs, err := tx.OpenChangeset(ctx, e.ID, pr.User.ID)
	if err != nil {
		return err
	}
	_, err = tx.AddPatch(ctx, cs.ID, p)
	return err
}

func (s *Server) registerBucketKeys(tags []string) {
	type bucketIn struct {
		Env string `path:"env"`
		ID  string `path:"id"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-bucket-keys", Method: http.MethodGet, Path: "/v1/environments/{env}/buckets/{id}/keys", Tags: tags,
		Summary: "A bucket's access keys", Description: "Oldest first. Secrets are never returned after creation."},
		func(ctx context.Context, in *bucketIn) (*struct {
			Body struct {
				Items []BucketKeyView `json:"items"`
			}
		}, error) {
			_, rec, err := s.bucket(ctx, authz.Read, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			keys, err := s.storage.svc.Keys(ctx, rec.Name)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &struct {
				Body struct {
					Items []BucketKeyView `json:"items"`
				}
			}{}
			out.Body.Items = make([]BucketKeyView, 0, len(keys))
			cur := currentKeyID(rec)
			for _, k := range keys {
				out.Body.Items = append(out.Body.Items, keyView(k, cur))
			}
			return out, nil
		})

	type createIn struct {
		Env  string `path:"env"`
		ID   string `path:"id"`
		Body struct {
			Name       string     `json:"name,omitempty" maxLength:"100"`
			Permission string     `json:"permission" enum:"read,readwrite" default:"readwrite"`
			ExpiresAt  *time.Time `json:"expiresAt,omitempty" doc:"The key stops working then; absent: never."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-bucket-key", Method: http.MethodPost, Path: "/v1/environments/{env}/buckets/{id}/keys", Tags: tags,
		Summary: "Create an access key", DefaultStatus: http.StatusCreated,
		Description: "A key for this bucket only. The secret is in this response and never again: store it now."},
		func(ctx context.Context, in *createIn) (*struct{ Body NewBucketKeyView }, error) {
			e, rec, err := s.bucket(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.ExpiresAt != nil && !in.Body.ExpiresAt.After(time.Now()) {
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "Expiry in the past", "Pick an expiry in the future, or none.")
			}
			k, secret, err := s.storage.svc.NewKey(ctx, nil, rec, in.Body.Name, in.Body.Permission, in.Body.ExpiresAt)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditStorage(ctx, e, "bucket.key_created", "bucket", rec.ResourceID, rec.Name, map[string]any{"accessKeyId": k.AccessKeyID, "permission": k.Permission})
			return &struct{ Body NewBucketKeyView }{NewBucketKeyView{keyView(k, ""), secret}}, nil
		})

	type revokeIn struct {
		Env     string `path:"env"`
		ID      string `path:"id"`
		KeyID   string `path:"keyId"`
		Confirm bool   `query:"confirm" doc:"Revoke the bucket's current key (services using ACCESS_KEY_ID stop working)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "revoke-bucket-key", Method: http.MethodDelete, Path: "/v1/environments/{env}/buckets/{id}/keys/{keyId}", Tags: tags,
		Summary: "Revoke an access key", DefaultStatus: http.StatusNoContent, Description: "The key stops working at once."},
		func(ctx context.Context, in *revokeIn) (*struct{}, error) {
			e, rec, err := s.bucket(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.KeyID == currentKeyID(rec) && !in.Confirm {
				return nil, problem(http.StatusConflict, "key_in_use", "This is the bucket's current key",
					"Services read it from ACCESS_KEY_ID and would lose access. Rotate the keys first (POST …/keys/rotate, then deploy), or revoke with ?confirm=true.")
			}
			if err := s.storage.svc.RevokeKey(ctx, rec, in.KeyID); err != nil {
				return nil, s.fail(err)
			}
			s.auditStorage(ctx, e, "bucket.key_revoked", "bucket", rec.ResourceID, rec.Name, map[string]any{"accessKeyId": in.KeyID})
			return &struct{}{}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "rotate-bucket-keys", Method: http.MethodPost, Path: "/v1/environments/{env}/buckets/{id}/keys/rotate", Tags: tags,
		Summary:     "Rotate the bucket's key",
		Description: "Makes a new key and stages it into the bucket's variables in your draft. The old key keeps working until you revoke it, so services keep running until they are redeployed with the new one."},
		func(ctx context.Context, in *bucketIn) (*struct{ Body NewBucketKeyView }, error) {
			e, rec, err := s.bucket(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if rec.DeletedAt != nil {
				return nil, problem(http.StatusGone, "bucket_deleted", "Bucket deleted", "Restore the bucket before rotating its keys.")
			}
			var out NewBucketKeyView
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				k, secret, err := s.storage.svc.NewKey(ctx, tx, rec, "Rotated "+time.Now().UTC().Format("2006-01-02"), "readwrite", nil)
				if err != nil {
					return err
				}
				v, err := s.storage.svc.SealVariables(ctx, tx, rec, k.AccessKeyID, secret)
				if err != nil {
					return err
				}
				out = NewBucketKeyView{keyView(k, ""), secret}
				return s.stagePatch(ctx, tx, e, domain.Patch{ResourceID: rec.ResourceID, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"variables": v})})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditStorage(ctx, e, "bucket.key_rotated", "bucket", rec.ResourceID, rec.Name, map[string]any{"accessKeyId": out.AccessKeyID})
			return &struct{ Body NewBucketKeyView }{out}, nil
		})
}

func (s *Server) registerBucketAdmin(tags []string) {
	type bucketIn struct {
		Env string `path:"env"`
		ID  string `path:"id"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "restore-bucket", Method: http.MethodPost, Path: "/v1/environments/{env}/buckets/{id}/restore", Tags: tags,
		Summary:     "Restore a deleted bucket",
		Description: "Stages the bucket resource back into your draft with the same id, name and variables; its data was kept. Applies when you deploy your changes, within the grace period (s3.buckets.delete_grace)."},
		func(ctx context.Context, in *bucketIn) (*struct{}, error) {
			e, rec, err := s.bucket(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if rec.DeletedAt == nil {
				return nil, problem(http.StatusConflict, "not_deleted", "Bucket isn't deleted", "Only a deleted bucket can be restored.")
			}
			if !time.Now().Before(s.storage.svc.GraceEnd(rec)) {
				return nil, problem(http.StatusGone, "grace_over", "Too late to restore", "The grace period ended and the data is being erased.")
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				return s.stagePatch(ctx, tx, e, domain.Patch{ResourceID: rec.ResourceID, Op: domain.PatchPut, Value: rec.Resource})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{}{}, nil
		})

	type emptyIn struct {
		Env  string `path:"env"`
		ID   string `path:"id"`
		Body struct {
			Confirm string `json:"confirm" doc:"The bucket's name (or S3 name), typed to confirm."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "empty-bucket", Method: http.MethodPost, Path: "/v1/environments/{env}/buckets/{id}/empty", Tags: tags,
		Summary: "Delete every object", Description: "Erases all objects and unfinished uploads' parts stay until they expire. Can't be undone. Up to s3.api.bulk_max objects per call."},
		func(ctx context.Context, in *emptyIn) (*struct {
			Body struct {
				Deleted   int  `json:"deleted"`
				Truncated bool `json:"truncated,omitempty"`
			}
		}, error) {
			e, rec, b, err := s.liveBucket(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var res domain.Resource
			_ = json.Unmarshal(rec.Resource, &res)
			if c := strings.TrimSpace(in.Body.Confirm); c == "" || c != rec.Name && c != res.Name {
				return nil, problem(http.StatusUnprocessableEntity, "confirmation_required", "Type the bucket's name",
					fmt.Sprintf("Emptying deletes every object for good. Send confirm: %q to go ahead.", res.Name))
			}
			var keys []string
			truncated, err := eachObject(ctx, b, "", setBucketBulkMax.Get(s.cfg, config.Instance), func(o *storagev1.ObjectInfo) error {
				keys = append(keys, o.Key)
				return nil
			})
			if err != nil {
				return nil, s.fail(storageErr(err))
			}
			n, err := deleteKeys(ctx, b, keys)
			if err != nil {
				return nil, s.fail(storageErr(err))
			}
			s.storage.svc.Forget(rec.Name)
			s.auditStorage(ctx, e, "bucket.emptied", "bucket", rec.ResourceID, rec.Name, map[string]any{"deleted": n})
			out := &struct {
				Body struct {
					Deleted   int  `json:"deleted"`
					Truncated bool `json:"truncated,omitempty"`
				}
			}{}
			out.Body.Deleted, out.Body.Truncated = n, truncated
			return out, nil
		})

	type eraseIn struct {
		Env     string `path:"env"`
		ID      string `path:"id"`
		Confirm string `query:"confirm" doc:"The bucket's S3 name, typed to confirm."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "erase-bucket", Method: http.MethodDelete, Path: "/v1/environments/{env}/buckets/{id}/data", Tags: tags,
		Summary: "Erase a deleted bucket now", DefaultStatus: http.StatusNoContent,
		Description: "Erases a deleted bucket's data without waiting for the grace period. Can't be undone. The bucket resource must already be deleted and deployed."},
		func(ctx context.Context, in *eraseIn) (*struct{}, error) {
			e, rec, err := s.bucket(ctx, authz.Manage, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != rec.Name {
				return nil, problem(http.StatusUnprocessableEntity, "confirmation_required", "Type the bucket's S3 name", fmt.Sprintf("Send ?confirm=%s to erase it for good.", rec.Name))
			}
			if err := s.storage.svc.Erase(ctx, rec); err != nil {
				if errors.Is(err, store.ErrInvalid) {
					return nil, problem(http.StatusConflict, "not_deleted", "Bucket isn't deleted", err.Error())
				}
				return nil, s.fail(err)
			}
			s.auditStorage(ctx, e, "bucket.erased", "bucket", rec.ResourceID, rec.Name, nil)
			return &struct{}{}, nil
		})
}
