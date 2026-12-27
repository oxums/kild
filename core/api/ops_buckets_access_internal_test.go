package api

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

func TestBucketAccessConfig(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	s := &Server{cfg: cfg}
	rule := map[string]any{"allowedOrigins": []any{"https://app.example.com"}, "allowedMethods": []any{"GET", "PUT"}, "maxAgeSeconds": float64(600)}
	for _, ok := range []map[string]any{
		{"publicRead": true, "publicList": true, "publicPrefixes": []any{"assets/"}},
		{"cors": []any{rule}},
		{"cors": []any{}, "publicPrefixes": []any{}},
		{"cors": nil}, // a reset
	} {
		if err := s.checkConfig(domain.KindBucket, ok); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	for _, c := range []struct {
		cfg  map[string]any
		want string
	}{
		{map[string]any{"cors": []any{map[string]any{"allowedOrigins": []any{"https://a.com/x"}, "allowedMethods": []any{"GET"}}}}, "has a path"},
		{map[string]any{"cors": []any{map[string]any{"allowedOrigins": []any{"*"}}}}, "no allowed method"},
		{map[string]any{"cors": []any{map[string]any{"allowedOrigins": "*", "allowedMethods": []any{"GET"}}}}, "config.cors"},
		{map[string]any{"publicPrefixes": []any{"/assets/"}}, "leading slash"},
		{map[string]any{"publicPrefixes": []any{""}}, "publicPrefixes.0 must have at least 1 character."},
		{map[string]any{"publicList": "yes"}, "Public listing is"},
	} {
		err := s.checkConfig(domain.KindBucket, c.cfg)
		if !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want ErrInvalid with %q", c.cfg, err, c.want)
		}
	}
	rules := make([]any, 3)
	for i := range rules {
		rules[i] = rule
	}
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "s3.gateway.cors.max_rules", 2, "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.checkConfig(domain.KindBucket, map[string]any{"cors": rules}); err == nil || !strings.Contains(err.Error(), "s3.gateway.cors.max_rules") {
		t.Errorf("rule limit: %v", err)
	}
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "s3.gateway.public.allowed", false, "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.checkConfig(domain.KindBucket, map[string]any{"publicRead": true}); err == nil || !strings.Contains(err.Error(), "s3.gateway.public.allowed") {
		t.Errorf("public off: %v", err)
	}
	if err := s.checkConfig(domain.KindBucket, map[string]any{"publicRead": false}); err != nil {
		t.Errorf("making a bucket private is always allowed: %v", err)
	}
}

func TestPublicURLs(t *testing.T) {
	if got := publicURLs("http://10.0.0.5:7690/", "media-x1y2z3", ""); !slices.Equal(got, []string{"http://10.0.0.5:7690/media-x1y2z3/"}) {
		t.Errorf("path-style: %v", got)
	}
	got := publicURLs("https://s3.example.com", "media-x1y2z3", "s3.example.com")
	if !slices.Equal(got, []string{"https://s3.example.com/media-x1y2z3/", "https://media-x1y2z3.s3.example.com/"}) {
		t.Errorf("virtual-host: %v", got)
	}
}
