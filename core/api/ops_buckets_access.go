package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/s3gw"
	"github.com/lu2000luk/kild/core/store"
)

// A bucket's public access and CORS rules (D164): bucket config, staged like
// every change. Public read, listing and prefixes are reviewed (they expose
// data); CORS rules apply at once.

// publicURLs are the base URLs of a public bucket: path-style on the
// endpoint, and virtual-host style when s3.gateway.host is set.
func publicURLs(endpoint, bucket, host string) []string {
	out := []string{strings.TrimSuffix(endpoint, "/") + "/" + bucket + "/"}
	if host != "" {
		scheme := "https"
		if u, err := url.Parse(endpoint); err == nil && u.Scheme != "" {
			scheme = u.Scheme
		}
		out = append(out, scheme+"://"+bucket+"."+host+"/")
	}
	return out
}

// checkBucketAccess validates the access keys a bucket config change sets.
func (s *Server) checkBucketAccess(cfg map[string]any) error {
	if on, _ := cfg["publicRead"].(bool); on && !s3gw.SetPublicAllowed.Get(s.cfg, config.Instance) {
		return fmt.Errorf("%w: config.publicRead: public buckets are turned off on this Kild (setting s3.gateway.public.allowed). Share objects with presigned links instead, or ask an admin to turn the setting on", store.ErrInvalid)
	}
	if raw, ok := cfg["publicPrefixes"]; ok && raw != nil {
		var pp []string
		if err := remarshal(raw, &pp); err != nil {
			return fmt.Errorf("%w: config.publicPrefixes must be a list of key prefixes like [\"assets/\"]: %v", store.ErrInvalid, err)
		}
		if err := s3gw.ValidatePrefixes(pp, s3gw.SetPublicMaxPrefixes.Get(s.cfg, config.Instance)); err != nil {
			return fmt.Errorf("%w: config.publicPrefixes: %v", store.ErrInvalid, err)
		}
	}
	if raw, ok := cfg["cors"]; ok && raw != nil {
		var rules []s3gw.CORSRule
		if err := remarshal(raw, &rules); err != nil {
			return fmt.Errorf("%w: config.cors must be a list of rules like [{\"allowedOrigins\": [\"https://app.example.com\"], \"allowedMethods\": [\"GET\"]}]: %v", store.ErrInvalid, err)
		}
		if err := s3gw.ValidateCORS(rules, s3gw.SetCORSMaxRules.Get(s.cfg, config.Instance)); err != nil {
			return fmt.Errorf("%w: config.cors: %v", store.ErrInvalid, err)
		}
	}
	return nil
}

// BucketAccessInput changes a bucket's public access and CORS rules; absent fields stay as they are.
type BucketAccessInput struct {
	PublicRead     *bool            `json:"publicRead,omitempty" doc:"Anyone with an object's URL can download it without a key (anonymous GET and HEAD). Refused while s3.gateway.public.allowed is off."`
	PublicList     *bool            `json:"publicList,omitempty" doc:"With publicRead: anyone can also list the keys (ListObjects)."`
	PublicPrefixes *[]string        `json:"publicPrefixes,omitempty" doc:"With publicRead: only keys under these prefixes are public ([] = the whole bucket). At most s3.gateway.public.max_prefixes."`
	CORS           *[]s3gw.CORSRule `json:"cors,omitempty" doc:"Replaces the bucket's CORS rules, first match wins ([] removes them, and setting s3.gateway.cors.origins applies). At most s3.gateway.cors.max_rules."`
}

func (s *Server) registerBucketAccess(tags []string) {
	type accessIn struct {
		Env  string `path:"env"`
		ID   string `path:"id" doc:"The bucket resource's id."`
		Body BucketAccessInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-bucket-access", Method: http.MethodPut, Path: "/v1/environments/{env}/buckets/{id}/access", Tags: tags,
		Summary: "Set public access and CORS",
		Description: "Stages the bucket's public access (publicRead, publicList, publicPrefixes) and CORS rules into your draft, like PutBucketCors and a public-read bucket policy on S3. " +
			"Public access changes are reviewed and take effect when applied; CORS-only changes apply at once where instant changes are on (envs.changes.instant_apply). " +
			"The S3 endpoint itself only reads them: GetBucketCors, GetBucketPolicy and GetBucketPolicyStatus. Returns the draft."},
		func(ctx context.Context, in *accessIn) (*changesetOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Stage, in.Env)
			if err != nil {
				return nil, s.fail(err)
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			if r := doc.Resources[in.ID]; r == nil || r.Kind != domain.KindBucket {
				return nil, problem(http.StatusNotFound, "no_bucket", "No such bucket",
					fmt.Sprintf("Environment %s has no bucket %s in your draft or its head. List them with GET /v1/environments/%s/buckets.", e.Name, in.ID, e.ID))
			}
			cfg := map[string]any{}
			b := in.Body
			if b.PublicRead != nil {
				cfg["publicRead"] = *b.PublicRead
			}
			if b.PublicList != nil {
				cfg["publicList"] = *b.PublicList
			}
			if b.PublicPrefixes != nil {
				cfg["publicPrefixes"] = *b.PublicPrefixes
			}
			if b.CORS != nil {
				cfg["cors"] = *b.CORS
			}
			if len(cfg) == 0 {
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "Nothing to change",
					"Send at least one of publicRead, publicList, publicPrefixes or cors.")
			}
			var plain map[string]any // CORS rules as the JSON shapes a config holds, for the schema check and the merge
			if err := remarshal(cfg, &plain); err != nil {
				return nil, s.fail(err)
			}
			ch := &changeIn{ID: e.ID}
			ch.Body.Op, ch.Body.ResourceID, ch.Body.Patch = "update", in.ID, &ResourcePatch{Config: plain}
			v, err := s.stage(ctx, p, e, ch)
			return csOut(v), s.fail(err)
		})
}
