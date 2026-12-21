package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/store"
)

// Leftovers of deleted users (D311): records an admin kept when deleting
// someone (D309) that nothing can use any more, listed so they can be deleted.

// leftoverKinds maps the API's kind names to record kinds.
var leftoverKinds = map[string]string{"git_credential": coding.KindGitCredential, "ai_key": ai.RecordUserKey}

// LeftoverRecord is one kept record. Never carries a secret.
type LeftoverRecord struct {
	Kind       string     `json:"kind" enum:"git_credential,ai_key"`
	ID         string     `json:"id" doc:"The record id, for DELETE /v1/team/leftovers/{userId}/{kind}/{id}."`
	Label      string     `json:"label" doc:"The git host, or the AI provider instance."`
	Hint       string     `json:"hint,omitempty" doc:"Git credentials: the token's prefix and last four characters. AI keys keep no hint."`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty" doc:"Git credentials: when a dev box last got it."`
}

// LeftoverUser is a deleted user and what they left.
type LeftoverUser struct {
	UserID         string           `json:"userId" doc:"The deleted user's id."`
	Email          string           `json:"email,omitempty" doc:"From the user.deleted audit entry; empty once it was pruned."`
	Name           string           `json:"name,omitempty"`
	GitCredentials int              `json:"gitCredentials"`
	AIKeys         int              `json:"aiKeys"`
	Records        []LeftoverRecord `json:"records" nullable:"false"`
}

// TeamLeftovers lists every deleted user who left records behind.
type TeamLeftovers struct {
	Users []LeftoverUser `json:"users" nullable:"false"`
}

func leftoverRecord(r *store.Record) LeftoverRecord {
	out := LeftoverRecord{ID: r.ID, CreatedAt: r.CreatedAt}
	// Decoded into fields that never include the sealed token or key.
	var d struct {
		Host       string     `json:"host"`
		Hint       string     `json:"hint"`
		LastUsedAt *time.Time `json:"lastUsedAt"`
		Instance   string     `json:"instance"`
		SetAt      time.Time  `json:"setAt"`
	}
	_ = json.Unmarshal(r.Data, &d) // an odd record still lists by id so it can be deleted
	if r.Kind == coding.KindGitCredential {
		out.Kind, out.Label, out.Hint, out.LastUsedAt = "git_credential", d.Host, d.Hint, d.LastUsedAt
	} else {
		out.Kind, out.Label = "ai_key", d.Instance
		if out.CreatedAt.IsZero() {
			out.CreatedAt = d.SetAt
		}
	}
	if out.Label == "" {
		out.Label = r.ID
	}
	return out
}

func (s *Server) registerTeamLeftovers(tags []string) {
	kinds := []string{coding.KindGitCredential, ai.RecordUserKey}

	huma.Register(s.api, huma.Operation{OperationID: "list-team-leftovers", Method: http.MethodGet, Path: "/v1/team/leftovers", Tags: tags,
		Summary: "Leftovers of deleted users (admins)",
		Description: "Git credentials and AI keys kept when their owner was deleted (?keepGitCredentials / ?keepAiKeys on DELETE /v1/team/users/{id}), grouped per former user. " +
			"Nothing can use them any more. Records of existing users are never listed. Secrets are never returned."},
		func(ctx context.Context, _ *empty) (*struct{ Body TeamLeftovers }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			owners, err := s.team.teams.Leftovers(ctx, p, kinds...)
			if err != nil {
				return nil, s.fail(err)
			}
			out := TeamLeftovers{Users: make([]LeftoverUser, 0, len(owners))}
			for _, o := range owners {
				u := LeftoverUser{UserID: o.UserID, Email: o.Email, Name: o.Name, Records: make([]LeftoverRecord, 0, len(o.Records))}
				for _, r := range o.Records {
					v := leftoverRecord(r)
					if v.Kind == "git_credential" {
						u.GitCredentials++
					} else {
						u.AIKeys++
					}
					u.Records = append(u.Records, v)
				}
				out.Users = append(out.Users, u)
			}
			return &struct{ Body TeamLeftovers }{out}, nil
		})

	type leftoversDeleteIn struct {
		UserID string `path:"userId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-team-leftovers", Method: http.MethodDelete, Path: "/v1/team/leftovers/{userId}", Tags: tags,
		Summary: "Delete everything a deleted user left (admins)", DefaultStatus: http.StatusNoContent,
		Description: "Deletes every kept git credential and AI key of a deleted user. 404 when there are none or the user still exists. Audited (user.leftovers_deleted) with counts only."},
		func(ctx context.Context, in *leftoversDeleteIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, err = s.team.teams.DeleteLeftovers(ctx, p, in.UserID, kinds...)
			return nil, s.fail(err)
		})

	type leftoverDeleteIn struct {
		UserID string `path:"userId"`
		Kind   string `path:"kind" enum:"git_credential,ai_key"`
		ID     string `path:"id" doc:"The record id from GET /v1/team/leftovers."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-team-leftover", Method: http.MethodDelete, Path: "/v1/team/leftovers/{userId}/{kind}/{id}", Tags: tags,
		Summary: "Delete one record a deleted user left (admins)", DefaultStatus: http.StatusNoContent,
		Description: "404 when it is gone or its owner still exists. Audited (user.leftovers_deleted) with the kind only."},
		func(ctx context.Context, in *leftoverDeleteIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.team.teams.DeleteLeftover(ctx, p, in.UserID, leftoverKinds[in.Kind], in.ID, kinds...))
		})
}
