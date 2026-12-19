package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Canvas notes (P2b, agent ui; D61): Markdown sticky notes on the canvas.
// They are layout, not infrastructure: like node positions they belong to the
// project (every environment of the project shows the same notes at the same
// places, next to the same nodes), they never create a revision, and editing
// them never deploys. Stored as records (kind canvas.note, scope project); each
// change is one event, note.updated or note.deleted, on the env.<id> topic of
// every environment in the project, so open canvases update live.

const kindNote = "canvas.note"

var (
	setNotesMax = config.NewInt("limits.canvas.notes", 500,
		config.Desc("Notes per project", "How many notes a project's canvas can hold."),
		config.Range(1, 10000), config.In(config.ScopeInstance, config.ScopeProject))
	setNoteChars = config.NewInt("limits.canvas.note_chars", 20000,
		config.Desc("Note length", "Longest note text, in characters."),
		config.Range(100, 1000000), config.In(config.ScopeInstance, config.ScopeProject))
)

// NoteColors are the theme palette's note colours (web: --color-note-<name>).
var NoteColors = []string{"yellow", "orange", "pink", "violet", "blue", "green", "grey"}

// CanvasNote is one sticky note on a project's canvas.
type CanvasNote struct {
	ID        string  `json:"id" doc:"note_… id."`
	X         float64 `json:"x" doc:"Left edge on the canvas, in canvas units (the same space as node positions)."`
	Y         float64 `json:"y" doc:"Top edge."`
	W         float64 `json:"w" minimum:"1" maximum:"10000" doc:"Width."`
	H         float64 `json:"h" minimum:"1" maximum:"10000" doc:"Height."`
	Color     string  `json:"color" enum:"yellow,orange,pink,violet,blue,green,grey" doc:"A colour of the theme's note palette, so notes read in every theme."`
	Text      string  `json:"text" doc:"Markdown."`
	CreatedBy string  `json:"createdBy,omitempty"`
	UpdatedBy string  `json:"updatedBy,omitempty"`
	UpdatedAt string  `json:"updatedAt,omitempty" format:"date-time"`
}

// CanvasNoteInput creates a note.
type CanvasNoteInput struct {
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	W     float64 `json:"w,omitempty" minimum:"0" maximum:"10000" doc:"0: 220."`
	H     float64 `json:"h,omitempty" minimum:"0" maximum:"10000" doc:"0: 150."`
	Color string  `json:"color,omitempty" doc:"Default: yellow."`
	Text  string  `json:"text,omitempty"`
}

// CanvasNotePatch edits a note. Nil fields are left alone.
type CanvasNotePatch struct {
	X     *float64 `json:"x,omitempty"`
	Y     *float64 `json:"y,omitempty"`
	W     *float64 `json:"w,omitempty" minimum:"1" maximum:"10000"`
	H     *float64 `json:"h,omitempty" minimum:"1" maximum:"10000"`
	Color *string  `json:"color,omitempty"`
	Text  *string  `json:"text,omitempty"`
}

// CanvasNoteRect is a note's place and size, for moving several at once.
type CanvasNoteRect struct {
	X float64  `json:"x"`
	Y float64  `json:"y"`
	W *float64 `json:"w,omitempty" minimum:"1" maximum:"10000"`
	H *float64 `json:"h,omitempty" minimum:"1" maximum:"10000"`
}

type noteData struct {
	X, Y, W, H float64
	Color      string
	Text       string
	CreatedBy  string `json:",omitempty"`
	UpdatedBy  string `json:",omitempty"`
}

func noteFrom(r *store.Record) (*CanvasNote, error) {
	var d noteData
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return nil, fmt.Errorf("note %s: %w", r.ID, err)
	}
	return &CanvasNote{ID: r.ID, X: d.X, Y: d.Y, W: d.W, H: d.H, Color: d.Color, Text: d.Text, CreatedBy: d.CreatedBy, UpdatedBy: d.UpdatedBy,
		UpdatedAt: r.UpdatedAt.UTC().Format("2006-01-02T15:04:05.000Z07:00")}, nil
}

func validNoteColor(c string) bool {
	for _, x := range NoteColors {
		if x == c {
			return true
		}
	}
	return false
}

func (s *Server) checkNote(projectID string, d *noteData) error {
	if !validNoteColor(d.Color) {
		return fmt.Errorf("%w: note colour %q is not one of %s", store.ErrInvalid, d.Color, strings.Join(NoteColors, ", "))
	}
	if max := setNoteChars.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}}); utf8.RuneCountInString(d.Text) > max {
		return fmt.Errorf("%w: the note is %d characters long, the limit is %d (setting limits.canvas.note_chars); split it into two notes or raise the limit", store.ErrInvalid, utf8.RuneCountInString(d.Text), max)
	}
	if d.W < 1 || d.H < 1 || d.W > 10000 || d.H > 10000 {
		return fmt.Errorf("%w: note size %gx%g is outside 1–10000", store.ErrInvalid, d.W, d.H)
	}
	return nil
}

// notesOf returns the project's notes, one query.
func (s *Server) notesOf(ctx context.Context, ops store.Ops, projectID string) ([]*CanvasNote, error) {
	out := []*CanvasNote{}
	p := store.Page{Limit: 10000}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: kindNote, Scope: "project", ScopeIDs: []string{projectID}}, p)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			n, err := noteFrom(r)
			if err != nil {
				return nil, err
			}
			out = append(out, n)
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

// emitNote tells every environment of the project (their canvases share the notes).
func emitNote(ctx context.Context, tx store.Tx, envs []*domain.Environment, kind, id string, v any) error {
	for _, e := range envs {
		if err := tx.Emit(store.NewEvent(ctx, domain.TopicEnv(e.ID), kind, id, v)); err != nil {
			return err
		}
	}
	return nil
}

// noteRecord loads a note of the project, or ErrNotFound.
func noteRecord(ctx context.Context, ops store.Ops, projectID, id string) (*store.Record, *noteData, error) {
	r, err := ops.GetRecord(ctx, kindNote, id)
	if err != nil {
		return nil, nil, err
	}
	if r.Scope != "project" || r.ScopeID != projectID {
		return nil, nil, fmt.Errorf("note %s: %w", id, store.ErrNotFound)
	}
	var d noteData
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return nil, nil, err
	}
	return r, &d, nil
}

func (s *Server) registerNotes() {
	tags := []string{"Canvas"}
	type listOut struct {
		Body struct {
			Items []*CanvasNote `json:"items"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-notes", Method: http.MethodGet, Path: "/v1/environments/{id}/notes", Tags: tags,
		Summary: "Canvas notes", Description: "The notes on the canvas. Notes belong to the project, like node positions, so every environment of the project shows the same ones. One query. Live: note.updated (the CanvasNote) and note.deleted on env.<id>."},
		func(ctx context.Context, in *idPath) (*listOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			items, err := s.notesOf(ctx, s.st, e.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &listOut{}
			out.Body.Items = items
			return out, nil
		})

	type createIn struct {
		ID   string `path:"id"`
		Body CanvasNoteInput
	}
	type noteOut struct {
		Body *CanvasNote
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-note", Method: http.MethodPost, Path: "/v1/environments/{id}/notes", Tags: tags,
		Summary: "Add a note", Description: "Adds a Markdown note to the canvas. Never creates a revision. At most limits.canvas.notes per project.", DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *createIn) (*noteOut, error) {
			var out *CanvasNote
			err := s.canvasWrite(ctx, in.ID, func(tx store.Tx, e *domain.Environment, envs []*domain.Environment, actor string) error {
				max := setNotesMax.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}})
				have, err := s.notesOf(ctx, tx, e.ProjectID)
				if err != nil {
					return err
				}
				if len(have) >= max {
					return fmt.Errorf("%w: this project already has %d notes, the limit (setting limits.canvas.notes); delete some or raise the limit", store.ErrConflict, max)
				}
				b := in.Body
				d := noteData{X: b.X, Y: b.Y, W: b.W, H: b.H, Color: b.Color, Text: b.Text, CreatedBy: actor, UpdatedBy: actor}
				if d.W == 0 {
					d.W = 220
				}
				if d.H == 0 {
					d.H = 150
				}
				if d.Color == "" {
					d.Color = "yellow"
				}
				if err := s.checkNote(e.ProjectID, &d); err != nil {
					return err
				}
				r := &store.Record{Kind: kindNote, Scope: "project", ScopeID: e.ProjectID, Data: mustJSON(d)}
				if err := tx.PutRecord(ctx, r); err != nil {
					return err
				}
				if out, err = noteFrom(r); err != nil {
					return err
				}
				return emitNote(ctx, tx, envs, "note.updated", r.ID, out)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &noteOut{out}, nil
		})

	type patchIn struct {
		ID     string `path:"id"`
		NoteID string `path:"noteId"`
		Body   CanvasNotePatch
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-note", Method: http.MethodPatch, Path: "/v1/environments/{id}/notes/{noteId}", Tags: tags,
		Summary: "Edit a note", Description: "Changes a note's text, colour, place or size. Fields left out stay as they are."},
		func(ctx context.Context, in *patchIn) (*noteOut, error) {
			var out *CanvasNote
			err := s.canvasWrite(ctx, in.ID, func(tx store.Tx, e *domain.Environment, envs []*domain.Environment, actor string) error {
				r, d, err := noteRecord(ctx, tx, e.ProjectID, in.NoteID)
				if err != nil {
					return err
				}
				b := in.Body
				for _, f := range []struct {
					dst *float64
					src *float64
				}{{&d.X, b.X}, {&d.Y, b.Y}, {&d.W, b.W}, {&d.H, b.H}} {
					if f.src != nil {
						*f.dst = *f.src
					}
				}
				if b.Color != nil {
					d.Color = *b.Color
				}
				if b.Text != nil {
					d.Text = *b.Text
				}
				d.UpdatedBy = actor
				if err := s.checkNote(e.ProjectID, d); err != nil {
					return err
				}
				r.Data = mustJSON(d)
				if err := tx.PutRecord(ctx, r); err != nil {
					return err
				}
				if out, err = noteFrom(r); err != nil {
					return err
				}
				return emitNote(ctx, tx, envs, "note.updated", r.ID, out)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &noteOut{out}, nil
		})

	type layoutIn struct {
		ID   string `path:"id"`
		Body struct {
			Notes map[string]CanvasNoteRect `json:"notes" doc:"Note id → new place (and size)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "move-notes", Method: http.MethodPut, Path: "/v1/environments/{id}/notes/layout", Tags: tags,
		Summary: "Move notes", Description: "Moves (and resizes) several notes in one transaction, as when a selection of nodes and notes is dragged. Unknown ids fail the whole request.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *layoutIn) (*empty, error) {
			err := s.canvasWrite(ctx, in.ID, func(tx store.Tx, e *domain.Environment, envs []*domain.Environment, actor string) error {
				for id, rect := range in.Body.Notes {
					r, d, err := noteRecord(ctx, tx, e.ProjectID, id)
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
					if err := s.checkNote(e.ProjectID, d); err != nil {
						return err
					}
					r.Data = mustJSON(d)
					if err := tx.PutRecord(ctx, r); err != nil {
						return err
					}
					n, err := noteFrom(r)
					if err != nil {
						return err
					}
					if err := emitNote(ctx, tx, envs, "note.updated", r.ID, n); err != nil {
						return err
					}
				}
				return nil
			})
			return nil, s.fail(err)
		})

	type delIn struct {
		ID     string `path:"id"`
		NoteID string `path:"noteId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-note", Method: http.MethodDelete, Path: "/v1/environments/{id}/notes/{noteId}", Tags: tags,
		Summary: "Delete a note", Description: "Removes the note from the canvas of every environment in the project.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *delIn) (*empty, error) {
			err := s.canvasWrite(ctx, in.ID, func(tx store.Tx, e *domain.Environment, envs []*domain.Environment, _ string) error {
				if _, _, err := noteRecord(ctx, tx, e.ProjectID, in.NoteID); err != nil {
					return err
				}
				if err := tx.DeleteRecord(ctx, kindNote, in.NoteID); err != nil {
					return err
				}
				return emitNote(ctx, tx, envs, "note.deleted", in.NoteID, nil)
			})
			if errors.Is(err, store.ErrNotFound) {
				return nil, s.fail(fmt.Errorf("note %s: %w (it was deleted already, or belongs to another project)", in.NoteID, store.ErrNotFound))
			}
			return nil, s.fail(err)
		})
}

// canvasWrite runs fn in one transaction with the project's environments, for
// the live events of canvas layout (notes, groups).
func (s *Server) canvasWrite(ctx context.Context, envID string, fn func(tx store.Tx, e *domain.Environment, envs []*domain.Environment, actor string) error) error {
	p, err := me(ctx)
	if err != nil {
		return err
	}
	e, _, err := s.Authz.Env(ctx, p, authz.Edit, envID)
	if err != nil {
		return err
	}
	envs, err := s.st.ListEnvironments(ctx, e.ProjectID)
	if err != nil {
		return err
	}
	return s.st.Tx(ctx, func(tx store.Tx) error { return fn(tx, e, envs, p.UserID()) })
}
