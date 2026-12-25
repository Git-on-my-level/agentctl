// Package route provides deterministic, advisory routing decisions.
// It never launches an agent or creates remote work.
package route

import (
	"fmt"
)

// builtinModelFamilies is the single canonical family→adapter table shared by
// BuiltinModelCatalog and AdapterForModelFamily. Cloud adapters are reachable
// only by their own explicit name.
var builtinModelFamilies = []ModelRecord{
	{Adapter: "codex", Aliases: []string{"gpt", "openai", "openai-gpt", "codex"}},
	{Adapter: "claude", Aliases: []string{"claude", "anthropic", "anthropic-claude"}},
	{Adapter: "cursor", Aliases: []string{"cursor", "composer", "grok", "cursor-composer", "cursor-grok"}},
	{Adapter: "omp", Aliases: []string{"glm", "omp", "open-weight", "open_weight", "openweight"}},
	{Adapter: "openclaw", Aliases: []string{"openclaw"}},
	{Adapter: "hermes", Aliases: []string{"hermes"}},
	{Adapter: "antigravity", Aliases: []string{"antigravity", "agy"}},
	{Adapter: "opencode", Aliases: []string{"opencode"}},
	{Adapter: "zcode", Aliases: []string{"zcode"}},
	{Adapter: "devin", Aliases: []string{"devin", "swe", "swe-2", "swe-2-high", "fusion"}},
	{Adapter: "devin-cloud", Aliases: []string{"devin-cloud"}},
	{Adapter: "codex-cloud", Aliases: []string{"codex-cloud"}},
	{Adapter: "claude-cloud", Aliases: []string{"claude-cloud"}},
	{Adapter: "antigravity-cloud", Aliases: []string{"antigravity-cloud"}},
	{Adapter: "cursor-cloud", Aliases: []string{"cursor-cloud"}},
}

// BuiltinModelCatalog returns a fresh copy of the canonical family→adapter map
// used when config has no preferred[] entries. Model slugs stay empty so
// callers still pick the native default.
func BuiltinModelCatalog() []ModelRecord {
	out := make([]ModelRecord, len(builtinModelFamilies))
	for i, rec := range builtinModelFamilies {
		rec.Aliases = append([]string(nil), rec.Aliases...)
		out[i] = rec
	}
	return out
}

// AdapterForModelFamily maps reviewed family aliases onto an adapter name using
// the same canonical table as BuiltinModelCatalog. Unknown families fail closed
// so callers pick an adapter explicitly.
func AdapterForModelFamily(family string) (string, error) {
	normalized := normalizeKeyword(family)
	if normalized == "" || normalized == "auto" {
		return "", nil
	}
	for _, rec := range builtinModelFamilies {
		if normalizeKeyword(rec.Adapter) == normalized {
			return rec.Adapter, nil
		}
		for _, alias := range rec.Aliases {
			if normalizeKeyword(alias) == normalized {
				return rec.Adapter, nil
			}
		}
	}
	return "", fmt.Errorf("unknown model family %q; select an adapter explicitly", family)
}
