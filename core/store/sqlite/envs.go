package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
)

// ---- environments ----

const envCols = `id, project_id, name, protected, protection, head_revision, created_at, updated_at`

func scanEnv(r scanner) (*domain.Environment, error) {
	var e domain.Environment
	var prot string
	var created, updated int64
	err := r.Scan(&e.ID, &e.ProjectID, &e.Name, &e.Protected, &prot, &e.HeadRevision, &created, &updated)
	if err == nil {
		err = fromJSON(prot, &e.Protection)
	}
	e.CreatedAt, e.UpdatedAt = fromMS(created), fromMS(updated)
	return &e, err
}

func (c *conn) CreateEnvironment(ctx context.Context, e *domain.Environment, doc *domain.Document) error {
	if e.Name == "" || e.ProjectID == "" {
		return invalid("environment needs a name and a project")
	}
	if doc == nil {
		doc = domain.NewDocument()
	}
	if err := doc.Validate(); err != nil {
		return invalid("%v", err)
	}
	if e.ID == "" {
		e.ID = domain.NewID(domain.PrefixEnvironment)
	}
	e.CreatedAt, e.UpdatedAt, e.HeadRevision = now(), now(), 1
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO environments (`+envCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			e.ID, e.ProjectID, e.Name, boolInt(e.Protected), toJSON(e.Protection), e.HeadRevision, ms(e.CreatedAt), ms(e.UpdatedAt)); err != nil {
			return mapErr(err)
		}
		rev := &domain.Revision{EnvironmentID: e.ID, Number: 1, Document: doc, Message: "Created environment", AuthorID: store.Actor(ctx), CreatedAt: e.CreatedAt}
		if err := c.insertRevision(ctx, rev); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicProject(e.ProjectID), "environment.created", e.ID, e)
	})
}

func (c *conn) GetEnvironment(ctx context.Context, id string) (*domain.Environment, error) {
	return queryOne(ctx, c.db, scanEnv, `SELECT `+envCols+` FROM environments WHERE id = ?`, id)
}

func (c *conn) ListEnvironments(ctx context.Context, projectIDs ...string) ([]*domain.Environment, error) {
	if len(projectIDs) == 0 {
		return []*domain.Environment{}, nil
	}
	return queryAll(ctx, c.db, scanEnv, `SELECT `+envCols+` FROM environments WHERE project_id IN (`+placeholders(len(projectIDs))+`) ORDER BY project_id, id`, anys(projectIDs)...)
}

func (c *conn) UpdateEnvironment(ctx context.Context, e *domain.Environment) error {
	if e.Name == "" {
		return invalid("environment name is required")
	}
	return c.write(ctx, func(c *conn) error {
		e.UpdatedAt = now()
		if err := c.db.QueryRowContext(ctx, `UPDATE environments SET name = ?, protected = ?, protection = ?, updated_at = ? WHERE id = ?
			RETURNING project_id, head_revision`, e.Name, boolInt(e.Protected), toJSON(e.Protection), ms(e.UpdatedAt), e.ID).Scan(&e.ProjectID, &e.HeadRevision); err != nil {
			return mapErr(err)
		}
		return c.Emit(
			store.NewEvent(ctx, domain.TopicProject(e.ProjectID), "environment.updated", e.ID, e),
			store.NewEvent(ctx, domain.TopicEnv(e.ID), "environment.updated", e.ID, e),
		)
	})
}

func (c *conn) DeleteEnvironment(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		var project string
		if err := c.db.QueryRowContext(ctx, `DELETE FROM environments WHERE id = ? RETURNING project_id`, id).Scan(&project); err != nil {
			return mapErr(err)
		}
		return c.Emit(
			store.NewEvent(ctx, domain.TopicProject(project), "environment.deleted", id, nil),
			store.NewEvent(ctx, domain.TopicEnv(id), "environment.deleted", id, nil),
		)
	})
}

// ---- revisions ----

const revCols = `environment_id, number, message, author_id, changeset_id, created_at`

func scanRev(withDoc bool) func(r scanner) (*domain.Revision, error) {
	return func(r scanner) (*domain.Revision, error) {
		var rev domain.Revision
		var created int64
		var doc string
		dest := []any{&rev.EnvironmentID, &rev.Number, &rev.Message, &rev.AuthorID, &rev.ChangesetID, &created}
		if withDoc {
			dest = append(dest, &doc)
		}
		if err := r.Scan(dest...); err != nil {
			return nil, err
		}
		rev.CreatedAt = fromMS(created)
		if withDoc {
			d, err := domain.ParseDocument([]byte(doc))
			if err != nil {
				return nil, fmt.Errorf("revision %s/%d: %w", rev.EnvironmentID, rev.Number, err)
			}
			rev.Document = d
		}
		return &rev, nil
	}
}

func (c *conn) insertRevision(ctx context.Context, r *domain.Revision) error {
	_, err := c.db.ExecContext(ctx, `INSERT INTO revisions (`+revCols+`, document) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		r.EnvironmentID, r.Number, r.Message, r.AuthorID, r.ChangesetID, ms(r.CreatedAt), toJSON(r.Document))
	return mapErr(err)
}

func (c *conn) GetRevision(ctx context.Context, envID string, number int64) (*domain.Revision, error) {
	if number == 0 {
		return queryOne(ctx, c.db, scanRev(true), `SELECT r.`+revColsPrefixed+`, r.document FROM revisions r
			JOIN environments e ON e.id = r.environment_id AND r.number = e.head_revision WHERE e.id = ?`, envID)
	}
	return queryOne(ctx, c.db, scanRev(true), `SELECT `+revCols+`, document FROM revisions WHERE environment_id = ? AND number = ?`, envID, number)
}

const revColsPrefixed = `environment_id, r.number, r.message, r.author_id, r.changeset_id, r.created_at`

func (c *conn) HeadDocuments(ctx context.Context, envIDs []string) (map[string]*domain.Revision, error) {
	out := make(map[string]*domain.Revision, len(envIDs))
	if len(envIDs) == 0 {
		return out, nil
	}
	revs, err := queryAll(ctx, c.db, scanRev(true), `SELECT r.`+revColsPrefixed+`, r.document FROM revisions r
		JOIN environments e ON e.id = r.environment_id AND r.number = e.head_revision
		WHERE e.id IN (`+placeholders(len(envIDs))+`)`, anys(envIDs)...)
	for _, r := range revs {
		out[r.EnvironmentID] = r
	}
	return out, err
}

func (c *conn) RevisionAt(ctx context.Context, envID string, at time.Time) (*domain.Revision, error) {
	return queryOne(ctx, c.db, scanRev(true), `SELECT `+revCols+`, document FROM revisions WHERE environment_id = ? AND created_at <= ? ORDER BY number DESC LIMIT 1`, envID, ms(at))
}

func (c *conn) RevisionsSince(ctx context.Context, envID string, number int64, since time.Time, limit int) ([]*domain.Revision, error) {
	return queryAll(ctx, c.db, scanRev(true), `SELECT `+revCols+`, document FROM revisions WHERE environment_id = ? AND number <= ? AND number >= COALESCE(
		(SELECT number FROM revisions WHERE environment_id = ? AND created_at <= ? ORDER BY number DESC LIMIT 1), 0) ORDER BY number DESC LIMIT ?`,
		envID, number, envID, ms(since), limit)
}

// Only the resources are objects by their id in a document. What is older than
// the id is not read (by a day, for a clock that was set back).
func (c *conn) LastRevisionWith(ctx context.Context, envID, resourceID string) (*domain.Revision, error) {
	made, _ := domain.IDTime(resourceID)
	return queryOne(ctx, c.db, scanRev(true), `SELECT `+revCols+`, document FROM revisions WHERE environment_id = ? AND document LIKE ? AND number > COALESCE(
		(SELECT number FROM revisions WHERE environment_id = ? AND created_at < ? ORDER BY number DESC LIMIT 1), 0) ORDER BY number DESC LIMIT 1`,
		envID, `%"`+resourceID+`":{%`, envID, ms(made.Add(-24*time.Hour)))
}

func (c *conn) ListRevisions(ctx context.Context, envID string, p store.Page) (store.List[*domain.Revision], error) {
	n := c.limit(p)
	var before int64
	if p.After != "" {
		var err error
		if before, err = strconv.ParseInt(p.After, 10, 64); err != nil {
			return store.List[*domain.Revision]{}, invalid("bad cursor %q", p.After)
		}
	}
	revs, err := queryAll(ctx, c.db, scanRev(false), `SELECT `+revCols+` FROM revisions
		WHERE environment_id = ? AND (? = 0 OR number < ?) ORDER BY number DESC LIMIT ?`, envID, before, before, n+1)
	return page(revs, n, func(r *domain.Revision) string { return strconv.FormatInt(r.Number, 10) }), err
}

func (c *conn) AppendRevision(ctx context.Context, envID string, expectHead int64, doc *domain.Document, message string) (*domain.Revision, error) {
	var rev *domain.Revision
	err := c.write(ctx, func(c *conn) error {
		var err error
		rev, err = c.appendRevision(ctx, envID, expectHead, doc, message, "")
		return err
	})
	return rev, err
}

// appendRevision is the compare-and-swap at the heart of the revision chain.
func (c *conn) appendRevision(ctx context.Context, envID string, expectHead int64, doc *domain.Document, message, changesetID string) (*domain.Revision, error) {
	if err := doc.Validate(); err != nil {
		return nil, invalid("%v", err)
	}
	prev, err := c.GetRevision(ctx, envID, expectHead)
	if err != nil {
		return nil, err
	}
	t := now()
	var project string
	if err := c.db.QueryRowContext(ctx, `UPDATE environments SET head_revision = head_revision + 1, updated_at = ?
		WHERE id = ? AND head_revision = ? RETURNING project_id`, ms(t), envID, expectHead).Scan(&project); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if _, gerr := c.GetEnvironment(ctx, envID); gerr != nil {
				return nil, gerr
			}
			return nil, fmt.Errorf("%w: head of %s is no longer %d", store.ErrConflict, envID, expectHead)
		}
		return nil, mapErr(err)
	}
	if err := c.keepTokens(ctx, envID, prev.Document, doc); err != nil {
		return nil, err
	}
	rev := &domain.Revision{EnvironmentID: envID, Number: expectHead + 1, Document: doc, Message: message,
		AuthorID: store.Actor(ctx), ChangesetID: changesetID, CreatedAt: t}
	if err := c.insertRevision(ctx, rev); err != nil {
		return nil, err
	}
	// Clients apply the patches to their cached document instead of refetching it.
	meta := *rev
	meta.Document = nil
	payload := struct {
		Revision *domain.Revision `json:"revision"`
		Patches  []domain.Patch   `json:"patches"`
	}{&meta, domain.PatchesBetween(prev.Document, doc)}
	return rev, c.emit(ctx, domain.TopicEnv(envID), "revision.created", envID, payload)
}

// keepTokens keeps the tokens revoked that somebody revoked, whatever brings
// older settings: the history, another environment, a draft of last week. What
// comes back after it was deleted gets the last generation it had.
func (c *conn) keepTokens(ctx context.Context, envID string, prev, doc *domain.Document) error {
	doc.KeepTokens(prev)
	for id, r := range doc.Resources {
		if r.Kind == domain.KindVolume || prev.Resources[id] != nil {
			continue
		}
		last, err := c.LastRevisionWith(ctx, envID, id)
		if errors.Is(err, store.ErrNotFound) { // it is new
			continue
		} else if err != nil {
			return err
		}
		doc.KeepTokens(last.Document)
	}
	return nil
}

// ---- changesets ----

const changesetCols = `id, environment_id, base_revision, state, message, author_id, patches, applied_revision, created_at, updated_at`

func scanChangeset(r scanner) (*domain.Changeset, error) {
	var cs domain.Changeset
	var patches string
	var created, updated int64
	err := r.Scan(&cs.ID, &cs.EnvironmentID, &cs.BaseRevision, &cs.State, &cs.Message, &cs.AuthorID, &patches, &cs.AppliedRevision, &created, &updated)
	if err == nil {
		err = fromJSON(patches, &cs.Patches)
	}
	if cs.Patches == nil {
		cs.Patches = []domain.Patch{}
	}
	cs.CreatedAt, cs.UpdatedAt = fromMS(created), fromMS(updated)
	return &cs, err
}

func (c *conn) OpenChangeset(ctx context.Context, envID, authorID string) (*domain.Changeset, error) {
	var cs *domain.Changeset
	err := c.write(ctx, func(c *conn) error {
		var err error
		cs, err = queryOne(ctx, c.db, scanChangeset, `SELECT `+changesetCols+` FROM changesets WHERE environment_id = ? AND author_id = ? AND state = 'draft'`, envID, authorID)
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		env, err := c.GetEnvironment(ctx, envID)
		if err != nil {
			return err
		}
		t := now()
		cs = &domain.Changeset{ID: domain.NewID(domain.PrefixChangeset), EnvironmentID: envID, BaseRevision: env.HeadRevision,
			State: domain.ChangesetDraft, AuthorID: authorID, Patches: []domain.Patch{}, CreatedAt: t, UpdatedAt: t}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO changesets (`+changesetCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			cs.ID, cs.EnvironmentID, cs.BaseRevision, cs.State, cs.Message, cs.AuthorID, toJSON(cs.Patches), 0, ms(t), ms(t)); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicEnv(envID), "changeset.created", cs.ID, cs)
	})
	return cs, err
}

func (c *conn) GetChangeset(ctx context.Context, id string) (*domain.Changeset, error) {
	return queryOne(ctx, c.db, scanChangeset, `SELECT `+changesetCols+` FROM changesets WHERE id = ?`, id)
}

func (c *conn) ListDrafts(ctx context.Context, authorID string) ([]*domain.Changeset, error) {
	return queryAll(ctx, c.db, scanChangeset, `SELECT `+changesetCols+` FROM changesets WHERE author_id = ? AND state = 'draft' ORDER BY id DESC`, authorID)
}

func (c *conn) DraftsIn(ctx context.Context, envIDs []string) ([]*domain.Changeset, error) {
	if len(envIDs) == 0 {
		return nil, nil
	}
	return queryAll(ctx, c.db, scanChangeset, `SELECT `+changesetCols+` FROM changesets WHERE state = 'draft' AND environment_id IN (`+placeholders(len(envIDs))+`) ORDER BY id DESC`, anys(envIDs)...)
}

func (c *conn) ListChangesets(ctx context.Context, envID string, state domain.ChangesetState) ([]*domain.Changeset, error) {
	return queryAll(ctx, c.db, scanChangeset, `SELECT `+changesetCols+` FROM changesets WHERE environment_id = ? AND (? = '' OR state = ?) ORDER BY id DESC`, envID, state, state)
}

// draft loads a changeset that must still be a draft.
func (c *conn) draft(ctx context.Context, id string) (*domain.Changeset, error) {
	cs, err := c.GetChangeset(ctx, id)
	if err != nil {
		return nil, err
	}
	if cs.State != domain.ChangesetDraft {
		return nil, fmt.Errorf("%w: changeset %s is %s", store.ErrConflict, id, cs.State)
	}
	return cs, nil
}

func (c *conn) savePatches(ctx context.Context, cs *domain.Changeset) error {
	cs.UpdatedAt = now()
	// No event here: the API publishes changeset.updated with the review view
	// (core/api publishDraft), the one shape clients get.
	return mustAffect(c.db.ExecContext(ctx, `UPDATE changesets SET patches = ?, message = ?, updated_at = ? WHERE id = ? AND state = 'draft'`,
		toJSON(cs.Patches), cs.Message, ms(cs.UpdatedAt), cs.ID))
}

func (c *conn) AddPatch(ctx context.Context, id string, p domain.Patch) (*domain.Changeset, error) {
	var cs *domain.Changeset
	err := c.write(ctx, func(c *conn) error {
		var err error
		if cs, err = c.draft(ctx, id); err != nil {
			return err
		}
		base, err := c.GetRevision(ctx, cs.EnvironmentID, cs.BaseRevision)
		if err != nil {
			return err
		}
		if cs.Patches, err = domain.ComposePatch(base.Document, cs.Patches, p); err != nil {
			return invalid("%v", err)
		}
		return c.savePatches(ctx, cs)
	})
	return cs, err
}

func (c *conn) RebaseChangeset(ctx context.Context, id string) (*domain.Changeset, error) {
	var cs *domain.Changeset
	err := c.write(ctx, func(c *conn) error {
		var err error
		if cs, err = c.draft(ctx, id); err != nil {
			return err
		}
		head, err := c.GetRevision(ctx, cs.EnvironmentID, 0)
		if err != nil || head.Number == cs.BaseRevision {
			return err
		}
		base, err := c.GetRevision(ctx, cs.EnvironmentID, cs.BaseRevision)
		if err != nil {
			return err
		}
		patches, err := domain.RebasePatches(base.Document, head.Document, head.Number, cs.Patches)
		if err != nil {
			return err
		}
		cs.Patches, cs.BaseRevision, cs.UpdatedAt = patches, head.Number, now()
		return mustAffect(c.db.ExecContext(ctx, `UPDATE changesets SET patches = ?, base_revision = ?, updated_at = ? WHERE id = ? AND state = 'draft'`,
			toJSON(cs.Patches), cs.BaseRevision, ms(cs.UpdatedAt), cs.ID))
	})
	return cs, err
}

func (c *conn) DiscardPatch(ctx context.Context, id, resourceID string) (*domain.Changeset, error) {
	var cs *domain.Changeset
	err := c.write(ctx, func(c *conn) error {
		var err error
		if cs, err = c.draft(ctx, id); err != nil {
			return err
		}
		cs.Patches = domain.DiscardPatch(cs.Patches, resourceID)
		return c.savePatches(ctx, cs)
	})
	return cs, err
}

func (c *conn) SetChangesetMessage(ctx context.Context, id, message string) error {
	return c.write(ctx, func(c *conn) error {
		cs, err := c.draft(ctx, id)
		if err != nil {
			return err
		}
		cs.Message = message
		return c.savePatches(ctx, cs)
	})
}

func (c *conn) DiscardChangeset(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		cs, err := c.draft(ctx, id)
		if err != nil {
			return err
		}
		if _, err := c.db.ExecContext(ctx, `UPDATE changesets SET state = 'discarded', updated_at = ? WHERE id = ?`, ms(now()), id); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicEnv(cs.EnvironmentID), "changeset.discarded", id, nil)
	})
}

func (c *conn) DraftDocument(ctx context.Context, id string) (*domain.Document, domain.DocumentDiff, error) {
	cs, err := c.GetChangeset(ctx, id)
	if err != nil {
		return nil, domain.DocumentDiff{}, err
	}
	base, err := c.GetRevision(ctx, cs.EnvironmentID, cs.BaseRevision)
	if err != nil {
		return nil, domain.DocumentDiff{}, err
	}
	doc, err := domain.ApplyPatches(base.Document, cs.Patches)
	if err != nil {
		return nil, domain.DocumentDiff{}, invalid("%v", err)
	}
	return doc, domain.Diff(base.Document, doc), nil
}

func (c *conn) ApplyChangeset(ctx context.Context, id string) (*domain.Revision, error) {
	var rev *domain.Revision
	err := c.write(ctx, func(c *conn) error {
		cs, err := c.draft(ctx, id)
		if err != nil {
			return err
		}
		if len(cs.Patches) == 0 {
			return invalid("changeset %s has no changes", id)
		}
		head, err := c.GetRevision(ctx, cs.EnvironmentID, 0)
		if err != nil {
			return err
		}
		var doc *domain.Document
		if head.Number == cs.BaseRevision {
			doc, err = domain.ApplyPatches(head.Document, cs.Patches)
		} else {
			base, berr := c.GetRevision(ctx, cs.EnvironmentID, cs.BaseRevision)
			if berr != nil {
				return berr
			}
			doc, err = domain.Rebase(base.Document, head.Document, head.Number, cs.Patches)
		}
		var ce *domain.ConflictError
		if errors.As(err, &ce) {
			return err // returned as is so callers can show each conflict
		}
		if err != nil {
			return invalid("%v", err)
		}
		msg := cs.Message
		if msg == "" {
			msg = fmt.Sprintf("Applied %d change(s)", len(cs.Patches))
		}
		if rev, err = c.appendRevision(ctx, cs.EnvironmentID, head.Number, doc, msg, cs.ID); err != nil {
			return err
		}
		cs.State, cs.AppliedRevision, cs.UpdatedAt = domain.ChangesetApplied, rev.Number, now()
		if _, err := c.db.ExecContext(ctx, `UPDATE changesets SET state = 'applied', applied_revision = ?, updated_at = ? WHERE id = ?`,
			rev.Number, ms(cs.UpdatedAt), id); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicEnv(cs.EnvironmentID), "changeset.applied", id, cs)
	})
	return rev, err
}
