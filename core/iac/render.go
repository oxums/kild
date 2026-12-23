package iac

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

// Tunables.
var (
	SetMaxBytes = config.NewInt("iac.file.max_bytes", 1<<20,
		config.Desc("Project file size limit", "The largest .kild/project.yaml plan and apply accept (and pull writes); larger files are refused with 413."),
		config.UnitOf("bytes"), config.Range(1<<10, 64<<20), config.IsAdvanced(), config.GroupOf("Infrastructure as code"))
	SetBaseEnvironment = config.NewString("iac.pull.base_environment", "production",
		config.Desc("Base environment on pull", "When kild pull exports several environments, this one becomes the file's base and the others are written as overrides of it. If it is not among them, the first by name is used."),
		config.In(config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Infrastructure as code"))
	// One resource by its key (one.go, D376).
	SetResourceRetries = config.NewInt("iac.resource.retries", 10,
		config.Desc("Retries when resources change at once", "Terraform changes many resources of an environment at the same time. A change that finds the environment changed meanwhile is made again on the newest revision, this many times, before it answers that the environment is busy."),
		config.Range(0, 100), config.IsAdvanced(), config.GroupOf("Infrastructure as code"))
	SetResourceRetryWait = config.NewDuration("iac.resource.retry_wait", 50*time.Millisecond,
		config.Desc("Wait before such a retry", "The first wait; it grows with each retry, and a random part keeps the changes from meeting again."),
		config.UnitOf("ms"), config.Range(1, 5000), config.IsAdvanced(), config.GroupOf("Infrastructure as code"))
)

// PullFile builds the file for live bodies by environment name: base becomes
// the file's base, every other environment a minimal merge patch over it. It returns the
// base used: base when present, else the first name.
func PullFile(project string, bodies map[string]*Body, base string, pr any) (*File, string) {
	names := sortedKeys(bodies)
	if _, ok := bodies[base]; !ok && len(names) > 0 {
		base = names[0]
	}
	f := &File{Version: Version, Project: project, Environments: map[string]any{}, PR: pr}
	if b := bodies[base]; b != nil {
		f.Body = *b
	}
	baseV := numValue(bodies[base])
	for _, n := range names {
		if n == base {
			f.Environments[n] = map[string]any{}
			continue
		}
		f.Environments[n] = domain.CreateMergePatch(baseV, numValue(bodies[n]))
	}
	return f, base
}

// CarryPR puts from's pr block, which the server does not store, on f. An
// evaluated file's block is a whole body, so what only f's base has is removed.
func CarryPR(f *File, from *Parsed) error {
	if !from.HasPR() {
		return nil
	}
	if from.at == nil {
		f.PR = from.RawPR()
		return nil
	}
	body, err := from.Body(PREnv)
	if err != nil {
		return err
	}
	f.PR = domain.CreateMergePatch(numValue(&f.Body), numValue(body))
	return nil
}

// numValue is v as JSON values with exact numbers.
func numValue(v any) any {
	raw, _ := json.Marshal(v)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	_ = dec.Decode(&out)
	return out
}

// Render writes the file as YAML (or JSON) in a stable form: fixed field
// order, sorted keys, defaults omitted, so pulling twice gives the same bytes.
// schemaURL, when set, goes in the editor comment (YAML) or $schema (JSON).
func Render(f *File, schemaURL string, asJSON bool) []byte {
	out := *f
	if asJSON {
		out.Schema = schemaURL
		b, _ := json.MarshalIndent(out, "", "  ")
		return append(b, '\n')
	}
	out.Schema = ""
	raw, _ := json.Marshal(out)
	var doc yaml.Node
	_ = yaml.Unmarshal(raw, &doc) // JSON is YAML; the node keeps the key order
	plain(&doc)
	var buf bytes.Buffer
	if schemaURL != "" {
		buf.WriteString("# yaml-language-server: $schema=" + schemaURL + "\n")
	}
	buf.WriteString("# Kild project file (docs/24-iac-file.md). Edit, then: kild plan, kild apply. Secrets are never stored here.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	_ = enc.Encode(&doc)
	_ = enc.Close()
	return buf.Bytes()
}

// plain drops the JSON (flow, quoted) styles so the encoder writes block YAML,
// quoting only what needs it; multi-line text becomes a literal block.
func plain(n *yaml.Node) {
	n.Style = 0
	if n.Kind == yaml.ScalarNode && n.Tag == "!!str" && strings.Contains(n.Value, "\n") && !hasTrailingSpace(n.Value) {
		n.Style = yaml.LiteralStyle
	}
	if n.Kind == yaml.MappingNode && len(n.Content) == 0 {
		n.Style = yaml.FlowStyle // {} stays on its line
	}
	for _, c := range n.Content {
		plain(c)
	}
}

func hasTrailingSpace(s string) bool {
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimRight(l, " \t") != l {
			return true
		}
	}
	return false
}
