package portableasset

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestEmbeddedDistributionMatchesCanonicalSources(t *testing.T) {
	assets, err := Distribution()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join("..", "..")
	for id, relative := range map[string]string{
		"portable-skill":         filepath.Join(root, "skills", "agentctl-portable", "SKILL.md"),
		"multica-runtime-bundle": filepath.Join(root, "distributions", "multica", "agentctl-portable.bundle.json"),
	} {
		asset, ok := assets[id]
		if !ok {
			t.Fatalf("embedded asset %s missing", id)
		}
		canonical, err := os.ReadFile(relative)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(asset.Bytes, canonical) {
			t.Fatalf("embedded %s differs from %s", id, relative)
		}
	}
	manifest, err := Manifest()
	if err != nil {
		t.Fatal(err)
	}
	canonicalManifest, err := os.ReadFile(filepath.Join(root, "distributions", "revision-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(manifest, canonicalManifest) {
		t.Fatal("embedded revision manifest differs from canonical source")
	}
}

// The always-loaded portable skill is an index.  Its detail lives in embedded
// references served by `agentctl help portable <topic>`; keep both honest.
func TestPortableSkillIndexStaysSmallAndReferencesMatchCanonicalSources(t *testing.T) {
	root := filepath.Join("..", "..")
	skill, err := os.ReadFile(filepath.Join(root, "skills", "agentctl-portable", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(skill) > 8192 {
		t.Fatalf("portable SKILL.md is %d bytes; keep the always-loaded index at or below 8192 and move detail to references/", len(skill))
	}
	references, err := References()
	if err != nil {
		t.Fatal(err)
	}
	canonicalDir := filepath.Join(root, "skills", "agentctl-portable", "references")
	entries, err := os.ReadDir(canonicalDir)
	if err != nil {
		t.Fatal(err)
	}
	canonical := map[string][]byte{}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".md" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(canonicalDir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		canonical[entry.Name()[:len(entry.Name())-len(".md")]] = data
	}
	if len(references) == 0 || len(references) != len(canonical) {
		t.Fatalf("embedded references=%d canonical=%d", len(references), len(canonical))
	}
	for _, reference := range references {
		want, ok := canonical[reference.Topic]
		if !ok {
			t.Fatalf("embedded reference %s has no canonical source", reference.Topic)
		}
		if !bytes.Equal(reference.Bytes, want) {
			t.Fatalf("embedded reference %s differs from skills/agentctl-portable/references", reference.Topic)
		}
		if !bytes.Contains(skill, []byte("`"+reference.Topic+"`")) {
			t.Fatalf("SKILL.md does not index reference %s", reference.Topic)
		}
		if _, ok, err := LookupReference(reference.Topic); err != nil || !ok {
			t.Fatalf("lookup %s ok=%v err=%v", reference.Topic, ok, err)
		}
	}
	for _, match := range regexp.MustCompile("help portable ([a-z-]+)").FindAllSubmatch(skill, -1) {
		if _, ok := canonical[string(match[1])]; !ok {
			t.Fatalf("SKILL.md names missing reference %s", match[1])
		}
	}
}
