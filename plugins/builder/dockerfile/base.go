package dockerfile

import (
	"regexp"
	"slices"
	"strings"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
)

// BaseRefs lists the images a Dockerfile's stages start FROM, for base image
// watch (D204): build arguments (args) and ARG defaults declared before the
// first FROM are substituted (the Dockerfile reference's scoping), stage
// aliases and scratch are skipped, a reference without a tag gets latest,
// and each image is listed once, in order. A digest pinned in the Dockerfile
// is kept: the core never reports a pinned base as moved.
func BaseRefs(text string, args map[string]string) []*builderv1.BaseImage {
	var out []*builderv1.BaseImage
	bases(text, args, func(ref, _ string) {
		bi := &builderv1.BaseImage{Ref: ref}
		if r, dg, ok := strings.Cut(ref, "@"); ok {
			bi.Ref, bi.Digest = r, dg
		}
		if !slices.ContainsFunc(out, func(b *builderv1.BaseImage) bool { return b.Ref == bi.Ref && b.Digest == bi.Digest }) {
			out = append(out, bi)
		}
	})
	return out
}

// compilesDotnet reports whether a stage has the .NET SDK and runs for the
// processor the image is for, and not for the machine's own.
func compilesDotnet(text string, args map[string]string) (found bool) {
	bases(text, args, func(ref, platform string) {
		found = found || platform == "" && strings.Contains(ref, "dotnet/sdk")
	})
	return found
}

// bases calls each with the image and the --platform of every stage that starts from one.
func bases(text string, args map[string]string, each func(ref, platform string)) {
	global := map[string]string{}
	stages := map[string]bool{}
	inStage := false
	for _, ins := range instructions(text) {
		kw, rest, _ := strings.Cut(ins, " ")
		switch strings.ToUpper(kw) {
		case "ARG":
			if inStage {
				continue // a stage's ARG never reaches a later FROM
			}
			for _, a := range strings.Fields(rest) {
				name, def, hasDef := strings.Cut(a, "=")
				if v, ok := args[name]; ok {
					global[name] = v
				} else if hasDef {
					global[name] = strings.Trim(def, `"'`)
				} else if _, ok := global[name]; !ok {
					global[name] = ""
				}
			}
		case "FROM":
			inStage = true
			fields, platform := strings.Fields(rest), ""
			for len(fields) > 0 && strings.HasPrefix(fields[0], "--") {
				if p, ok := strings.CutPrefix(fields[0], "--platform="); ok && !strings.Contains(p, "TARGET") {
					platform = p
				}
				fields = fields[1:]
			}
			if len(fields) == 0 {
				continue
			}
			ref := expand(fields[0], global)
			name := strings.ToLower(ref)
			skip := ref == "" || name == "scratch" || stages[name] || strings.Contains(ref, "$")
			if len(fields) >= 3 && strings.EqualFold(fields[1], "AS") {
				stages[strings.ToLower(fields[2])] = true // later stages may start FROM it
			}
			if skip {
				continue
			}
			each(withTag(ref), platform)
		}
	}
}

var varRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::([-+])([^}]*))?\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// expand substitutes $NAME, ${NAME}, ${NAME:-default} and ${NAME:+alt}.
func expand(s string, vars map[string]string) string {
	return varRe.ReplaceAllStringFunc(s, func(m string) string {
		p := varRe.FindStringSubmatch(m)
		name := p[1] + p[4]
		v, set := vars[name]
		switch p[2] {
		case "-":
			if v == "" {
				return p[3]
			}
		case "+":
			if set && v != "" {
				return p[3]
			}
			return ""
		}
		if !set {
			return m // unknown: left as is, so the reference is skipped
		}
		return v
	})
}

// withTag adds :latest to a reference with neither tag nor digest.
func withTag(ref string) string {
	if strings.Contains(ref, "@") {
		return ref
	}
	if strings.Contains(lastSegment(ref), ":") {
		return ref
	}
	return ref + ":latest"
}

// BaseImages reports the base images of the Dockerfile this job built.
func (f *frontend) BaseImages(j *bk.Job) []*builderv1.BaseImage {
	text := j.Req.GetSource().GetDockerfileInline()
	if text == "" {
		path, _ := f.find(j.Checkout, j.Req.GetSource())
		if path == "" {
			return nil
		}
		b, err := j.Checkout.ReadFile(path)
		if err != nil {
			return nil
		}
		text = string(b)
	}
	return BaseRefs(text, j.Req.GetBuildArgs())
}
