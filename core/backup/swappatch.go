package backup

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// NewVolume is a volume with restored data, and the one whose place it takes.
type NewVolume struct {
	Old    string           // the volume it replaces; "": it only comes into the project
	ID     string           // its own resource id to be
	Volume *domain.Resource // and that resource; its name gets a number when it is taken
}

// SwapVolumes is doc with news in the places of the volumes they replace, all
// at once. at is the document those places were read from, which doc may be
// ahead of: in a draft, what an earlier swap put into a place gives way. A
// volume that was there before does not, and neither does a missing place.
func SwapVolumes(doc, at *domain.Document, news ...NewVolume) (*domain.Document, error) {
	next := doc.Clone()
	for _, n := range news {
		v := *n.Volume
		v.Name = uniqueName(next, v.Name)
		next.Resources[n.ID] = &v
		if n.Old == "" {
			continue
		}
		from := at
		if len(attachedBy(at, n.Old)) == 0 { // attached since, if at all
			from = doc
		}
		for _, id := range attachedBy(from, n.Old) {
			for _, a := range from.Resources[id].Volumes {
				if a.Volume != n.Old {
					continue
				}
				i := placeOf(next.Resources[id], a, at)
				if i < 0 {
					name := from.Resources[id].Name
					return nil, problemf("place_gone", "Your changes leave no place for the new volume", fmt.Sprintf("It takes the place of the volume that %s has at %s, and changes of yours that are not deployed yet remove that.", name, a.MountPath),
						"Open Review and discard the change to "+name+", then try again.", store.ErrConflict)
				}
				next.Resources[id].Volumes[i].Volume = n.ID
			}
		}
	}
	return next, nil
}

// placeOf is where r has volume a now: under its id, else at its path as a
// volume that at does not know. -1: nowhere.
func placeOf(r *domain.Resource, a domain.VolumeAttachment, at *domain.Document) int {
	if r == nil {
		return -1
	}
	if i := slices.IndexFunc(r.Volumes, func(x domain.VolumeAttachment) bool { return x.Volume == a.Volume }); i >= 0 {
		return i
	}
	return slices.IndexFunc(r.Volumes, func(x domain.VolumeAttachment) bool {
		return x.MountPath == a.MountPath && at.Resources[x.Volume] == nil
	})
}

// StageSwap puts news into author's draft of an environment and returns it
// with the document it makes. The draft moves to the newest revision first: on
// an older one it may not know the volumes that are replaced. A new volume gets
// the backup schedule of the one whose place it takes.
func StageSwap(ctx context.Context, tx store.Ops, envID, author string, at *domain.Document, news ...NewVolume) (*domain.Changeset, *domain.Document, error) {
	cs, err := tx.OpenChangeset(ctx, envID, author)
	if err != nil {
		return nil, nil, err
	}
	if cs, err = tx.RebaseChangeset(ctx, cs.ID); err != nil {
		return nil, nil, err
	}
	draft, _, err := tx.DraftDocument(ctx, cs.ID)
	if err != nil {
		return nil, nil, err
	}
	next, err := SwapVolumes(draft, at, news...)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range domain.PatchesBetween(draft, next) {
		if cs, err = tx.AddPatch(ctx, cs.ID, p); err != nil {
			return nil, nil, err
		}
	}
	for _, n := range news {
		if n.Old == "" {
			continue
		}
		if err := CarryPolicy(ctx, tx, envID, n.Old, n.ID); err != nil {
			return nil, nil, err
		}
	}
	return cs, next, nil
}

// CarryPolicy gives the volume to the backup schedule of from, which it takes the
// place of: backups of files are set for a volume, and would end silently else.
// from keeps its own.
func CarryPolicy(ctx context.Context, tx store.Ops, envID, from, to string) error {
	p, err := tx.GetBackupPolicy(ctx, envID, from)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	next := *p
	next.ResourceID = to
	return tx.PutBackupPolicy(ctx, &next)
}
