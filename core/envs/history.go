package envs

import (
	"strings"

	"github.com/lu2000luk/kild/core/domain"
)

// Environment history (docs/17 "Environment history and time travel", P2b
// view): any past revision is shown as it was (canvas, settings, variable
// names with changed markers, deployments), two revisions can be compared,
// and "restore configuration to this point" stages the difference as a
// normal changeset, never applied directly.
//
// Designs followed: Google Docs / Figma version history (a timeline of
// versions, "restore this version" makes a new version on top instead of
// rewriting history), and Git's revert (undo by a new commit). Secret values
// never leave the server here: variables show names and whether they
// differ from the head, like Vercel's and Railway's deployment variable views.

// Masked replaces a variable value in history views.
const Masked = "•••"

// VarMark says how a variable at a past revision relates to the head.
type VarMark string

const (
	VarSame    VarMark = "same"
	VarChanged VarMark = "changed" // the value differs from the head
	VarGone    VarMark = "gone"    // the head no longer has it
)

// RedactedDocument is a past document with every variable value masked,
// and per resource ("" = shared variables) how each variable compares with the head.
type RedactedDocument struct {
	Document *domain.Document              `json:"document"`
	Marks    map[string]map[string]VarMark `json:"marks" doc:"Resource id (\"\" = shared variables) → variable name → same, changed or gone, compared with the head."`
}

// Redact masks the variable values of doc and marks each against head.
func Redact(doc, head *domain.Document) RedactedDocument {
	out := RedactedDocument{Document: doc.Clone(), Marks: map[string]map[string]VarMark{}}
	mark := func(rid string, vars map[string]domain.Variable, headVars map[string]domain.Variable) {
		if len(vars) == 0 {
			return
		}
		m := map[string]VarMark{}
		for k, v := range vars {
			h, ok := headVars[k]
			switch {
			case !ok:
				m[k] = VarGone
			case h != v:
				m[k] = VarChanged
			default:
				m[k] = VarSame
			}
			if v.Value != "" {
				v.Value = Masked
			}
			vars[k] = v
		}
		out.Marks[rid] = m
	}
	var headShared map[string]domain.Variable
	if head != nil {
		headShared = head.SharedVariables
	}
	mark("", out.Document.SharedVariables, headShared)
	for id, r := range out.Document.Resources {
		var hv map[string]domain.Variable
		if head != nil && head.Resources[id] != nil {
			hv = head.Resources[id].Variables
		}
		mark(id, r.Variables, hv)
	}
	return out
}

// RedactDiff masks variable values in a diff: changed markers stay, values go.
func RedactDiff(d domain.DocumentDiff) domain.DocumentDiff {
	// Resources hold values under /variables (their /sharedVariables is a list of names); the document under /sharedVariables.
	fix := func(fs []domain.FieldChange, prefix string) []domain.FieldChange {
		out := make([]domain.FieldChange, len(fs))
		for i, f := range fs {
			if strings.HasPrefix(f.Path, prefix) {
				f.Before, f.After = mask(f.Before), mask(f.After)
			}
			out[i] = f
		}
		return out
	}
	out := domain.DocumentDiff{Resources: make([]domain.ResourceDiff, len(d.Resources)), Fields: fix(d.Fields, "/sharedVariables")}
	for i, r := range d.Resources {
		r.Fields = fix(r.Fields, "/variables")
		out.Resources[i] = r
	}
	return out
}

// mask replaces string leaves (values) with Masked, keeping map keys (names) and flags.
func mask(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		if x == "" {
			return x
		}
		return Masked
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = mask(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = mask(e)
		}
		return out
	}
	return v
}
