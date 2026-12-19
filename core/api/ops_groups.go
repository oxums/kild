package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Canvas groups (D152): coloured boxes that gather cards on the canvas, like
// Railway's service groups and Figma sections. Purely visual: like notes and
// node positions they belong to the project, never create a revision and
// never touch deploys or the changeset. Membership is not stored: a card is
// in a group when its centre is inside the box (web/src/canvas/groups-geom.ts),
// so it holds in every environment of the project, whatever ids the copies
// of a service have. Stored as records (kind canvas.group, scope project);
// each change is group.updated or group.deleted on every env.<id> topic of
// the project.

const kindGroup = "canvas.group"

var setGroupsMax = config.NewInt("limits.canvas.groups", 200,
	config.Desc("Groups per project", "How many groups a project's canvas can hold."),
	config.Range(1, 10000), config.In(config.ScopeInstance, config.ScopeProject))

const groupTitleMax = 80

// CanvasGroup is one group box on a project's canvas.
type CanvasGroup struct {
	ID        string      `json:"id" doc:"group_… id."`
	X         float64     `json:"x" doc:"Left edge on the canvas, in canvas units (the same space as node positions)."`
	Y         float64     `json:"y" doc:"Top edge."`
	W         float64     `json:"w" minimum:"1" maximum:"100000" doc:"Width."`
	H         float64     `json:"h" minimum:"1" maximum:"100000" doc:"Height."`
	Title     string      `json:"title" doc:"Shown in the box's header."`
	Icon      domain.Icon `json:"icon,omitzero" doc:"Shown before the title; empty for none."`
	Color     string      `json:"color,omitempty" doc:"#rrggbb; empty: the first colour of the palette setting ui.canvas.group.colors."`
	CreatedBy string      `json:"createdBy,omitempty"`
	UpdatedBy string      `json:"updatedBy,omitempty"`
	UpdatedAt string      `json:"updatedAt,omitempty" format:"date-time"`
}

// CanvasGroupInput creates a group.
type CanvasGroupInput struct {
	X     float64     `json:"x"`
	Y     float64     `json:"y"`
	W     float64     `json:"w" minimum:"1" maximum:"100000"`
	H     float64     `json:"h" minimum:"1" maximum:"100000"`
	Title string      `json:"title,omitempty" maxLength:"80" doc:"Default: Group."`
	Icon  domain.Icon `json:"icon,omitzero"`
	Color string      `json:"color,omitempty" doc:"#rrggbb, or empty for the palette's first colour."`
}

// CanvasGroupPatch edits a group. Nil fields are left alone.
type CanvasGroupPatch struct {
	X     *float64     `json:"x,omitempty"`
	Y     *float64     `json:"y,omitempty"`
	W     *float64     `json:"w,omitempty" minimum:"1" maximum:"100000"`
	H     *float64     `json:"h,omitempty" minimum:"1" maximum:"100000"`
	Title *string      `json:"title,omitempty" maxLength:"80"`
	Icon  *domain.Icon `json:"icon,omitempty" doc:"An empty icon ({}) removes it."`
	Color *string      `json:"color,omitempty"`
}

// CanvasGroupRect is a group's place and size, for moving several at once.
type CanvasGroupRect struct {
	X float64  `json:"x"`
	Y float64  `json:"y"`
	W *float64 `json:"w,omitempty" minimum:"1" maximum:"100000"`
	H *float64 `json:"h,omitempty" minimum:"1" maximum:"100000"`
}

type groupData struct {
	X, Y, W, H float64
	Title      string
	Icon       domain.Icon `json:",omitzero"`
	Color      string      `json:",omitempty"`
	CreatedBy  string      `json:",omitempty"`
	UpdatedBy  string      `json:",omitempty"`
}

func groupFrom(r *store.Record) (*CanvasGroup, error) {
	var d groupData
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return nil, fmt.Errorf("group %s: %w", r.ID, err)
	}
	return &CanvasGroup{ID: r.ID, X: d.X, Y: d.Y, W: d.W, H: d.H, Title: d.Title, Icon: d.Icon, Color: d.Color, CreatedBy: d.CreatedBy, UpdatedBy: d.UpdatedBy,
		UpdatedAt: r.UpdatedAt.UTC().Format("2006-01-02T15:04:05.000Z07:00")}, nil
}

func checkGroup(d *groupData) error {
	if d.Color != "" && !domain.IsHexColor(d.Color) {
		return fmt.Errorf("%w: group colour %q is not #rrggbb; pick one from the Colour menu or leave it empty for the palette's first colour", store.ErrInvalid, d.Color)
	}
	if !d.Icon.Valid() {
		return fmt.Errorf("%w: group icon %+v needs a kind (emoji, lucide, svgl or upload) and a value, or neither to show no icon", store.ErrInvalid, d.Icon)
	}
	if n := utf8.RuneCountInString(d.Title); n > groupTitleMax {
		return fmt.Errorf("%w: the group title is %d characters long, the limit is %d; shorten it", store.ErrInvalid, n, groupTitleMax)
	}
	if d.W < 1 || d.H < 1 || d.W > 100000 || d.H > 100000 {
		return fmt.Errorf("%w: group size %gx%g is outside 1 to 100000", store.ErrInvalid, d.W, d.H)
	}
	return nil
}

// groupsOf returns the project's groups, one query per page of 10000.
func groupsOf(ctx context.Context, ops store.Ops, projectID string) ([]*CanvasGroup, error) {
	out := []*CanvasGroup{}
	p := store.Page{Limit: 10000}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: kindGroup, Scope: "project", ScopeIDs: []string{projectID}}, p)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			g, err := groupFrom(r)
			if err != nil {
				return nil, err
			}
			out = append(out, g)
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

// groupRecord loads a group of the project, or ErrNotFound.
func groupRecord(ctx context.Context, ops store.Ops, projectID, id string) (*store.Record, *groupData, error) {
	r, err := ops.GetRecord(ctx, kindGroup, id)
	if err != nil {
		return nil, nil, err
	}
	if r.Scope != "project" || r.ScopeID != projectID {
		return nil, nil, fmt.Errorf("group %s: %w", id, store.ErrNotFound)
	}
	var d groupData
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return nil, nil, err
	}
	return r, &d, nil
}

// putGroup validates, saves and announces a group.
func putGroup(ctx context.Context, tx store.Tx, envs []*domain.Environment, r *store.Record, d *groupData) (*CanvasGroup, error) {
	if err := checkGroup(d); err != nil {
		return nil, err
	}
	r.Data = mustJSON(d)
	if err := tx.PutRecord(ctx, r); err != nil {
		return nil, err
	}
	g, err := groupFrom(r)
	if err != nil {
		return nil, err
	}
	return g, emitNote(ctx, tx, envs, "group.updated", r.ID, g)
}

func (s *Server) registerGroups() {
	tags := []string{"Canvas"}
	type listOut struct {
		Body struct {
			Items []*CanvasGroup `json:"items"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-groups", Method: http.MethodGet, Path: "/v1/environments/{id}/groups", Tags: tags,
		Summary: "Canvas groups", Description: "The group boxes on the canvas. Groups belong to the project, like node positions, so every environment of the project shows the same ones. " +
			"A card is in a group when its centre is inside the box. One query. Live: group.updated (the CanvasGroup) and group.deleted on env.<id>."},
		func(ctx context.Context, in *idPath) (*listOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			items, err := groupsOf(ctx, s.st, e.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &listOut{}
			out.Body.Items = items
			return out, nil
		})

	type groupOut struct {
		Body *CanvasGroup
	}
	type createIn struct {
		ID   string `path:"id"`
		Body CanvasGroupInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-group", Method: http.MethodPost, Path: "/v1/environments/{id}/groups", Tags: tags,
		Summary: "Add a group", Description: "Adds a group box to the canvas. Cards whose centre is inside it are in the group. Never creates a revision. At most limits.canvas.groups per project.", DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *createIn) (*groupOut, error) {
			var out *CanvasGroup
			err := s.canvasWrite(ctx, in.ID, func(tx store.Tx, e *domain.Environment, envs []*domain.Environment, actor string) error {
				max := setGroupsMax.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}})
				have, err := groupsOf(ctx, tx, e.ProjectID)
				if err != nil {
					return err
				}
				if len(have) >= max {
					return fmt.Errorf("%w: this project already has %d groups, the limit (setting limits.canvas.groups); delete some or raise the limit", store.ErrConflict, max)
				}
				b := in.Body
				d := &groupData{X: b.X, Y: b.Y, W: b.W, H: b.H, Title: b.Title, Icon: b.Icon, Color: b.Color, CreatedBy: actor, UpdatedBy: actor}
				if d.Title == "" {
					d.Title = "Group"
				}
				out, err = putGroup(ctx, tx, envs, &store.Record{Kind: kindGroup, Scope: "project", ScopeID: e.ProjectID}, d)
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &groupOut{out}, nil
		})

	type patchIn struct {
		ID      string `path:"id"`
		GroupID string `path:"groupId"`
		Body    CanvasGroupPatch
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-group", Method: http.MethodPatch, Path: "/v1/environments/{id}/groups/{groupId}", Tags: tags,
		Summary: "Edit a group", Description: "Changes a group's title, icon, colour, place or size. Fields left out stay as they are. Moving a box never moves cards: move them with save-positions and move-notes."},
		func(ctx context.Context, in *patchIn) (*groupOut, error) {
			var out *CanvasGroup
			err := s.canvasWrite(ctx, in.ID, func(tx store.Tx, e *domain.Environment, envs []*domain.Environment, actor string) error {
				r, d, err := groupRecord(ctx, tx, e.ProjectID, in.GroupID)
				if err != nil {
					return err
				}
				b := in.Body
				for _, f := range []struct{ dst, src *float64 }{{&d.X, b.X}, {&d.Y, b.Y}, {&d.W, b.W}, {&d.H, b.H}} {
					if f.src != nil {
						*f.dst = *f.src
					}
				}
				if b.Title != nil {
					d.Title = *b.Title
				}
				if b.Icon != nil {
					d.Icon = *b.Icon
				}
				if b.Color != nil {
					d.Color = *b.Color
				}
				d.UpdatedBy = actor
				out, err = putGroup(ctx, tx, envs, r, d)
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &groupOut{out}, nil
		})

	type layoutIn struct {
		ID   string `path:"id"`
		Body struct {
			Groups map[string]CanvasGroupRect `json:"groups" doc:"Group id → new place (and size)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "move-groups", Method: http.MethodPut, Path: "/v1/environments/{id}/groups/layout", Tags: tags,
		Summary: "Move groups", Description: "Moves (and resizes) several groups in one transaction, as when a group is dragged with the groups inside it. Unknown ids fail the whole request.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *layoutIn) (*empty, error) {
			return nil, s.fail(s.canvasWrite(ctx, in.ID, func(tx store.Tx, e *domain.Environment, envs []*domain.Environment, actor string) error {
				for id, rect := range in.Body.Groups {
					r, d, err := groupRecord(ctx, tx, e.ProjectID, id)
					if err != nil {
						return err
					}
					d.X, d.Y = rect.X, rect.Y
					if rect.W != nil {
						d.W = *rect.W
					}
					if rect.H != nil {
						d.H = *rect.H
					}
					d.UpdatedBy = actor
					if _, err := putGroup(ctx, tx, envs, r, d); err != nil {
						return err
					}
				}
				return nil
			}))
		})

	type delIn struct {
		ID      string `path:"id"`
		GroupID string `path:"groupId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-group", Method: http.MethodDelete, Path: "/v1/environments/{id}/groups/{groupId}", Tags: tags,
		Summary: "Delete a group", Description: "Removes the box from the canvas of every environment in the project. The cards in it stay where they are.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *delIn) (*empty, error) {
			err := s.canvasWrite(ctx, in.ID, func(tx store.Tx, e *domain.Environment, envs []*domain.Environment, _ string) error {
				if _, _, err := groupRecord(ctx, tx, e.ProjectID, in.GroupID); err != nil {
					return err
				}
				if err := tx.DeleteRecord(ctx, kindGroup, in.GroupID); err != nil {
					return err
				}
				return emitNote(ctx, tx, envs, "group.deleted", in.GroupID, nil)
			})
			if errors.Is(err, store.ErrNotFound) {
				return nil, s.fail(fmt.Errorf("group %s: %w (it was deleted already, or belongs to another project)", in.GroupID, store.ErrNotFound))
			}
			return nil, s.fail(err)
		})
}
