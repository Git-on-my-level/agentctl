package route

import "testing"

func TestAdapterForModelFamily(t *testing.T) {
	cases := map[string]string{
		"":             "",
		"auto":         "",
		"openclaw":     "openclaw",
		"zcode":        "zcode",
		"devin":        "devin",
		"swe":          "devin",
		"fusion":       "devin",
		"glm":          "omp",
		"open_weight":  "omp",
		"opencode":     "opencode",
		"gpt":          "codex",
		"grok":         "cursor",
		"claude":       "claude",
		"swe-2":        "devin",
		"codex-cloud":  "codex-cloud",
		"claude-cloud": "claude-cloud",
		"cursor-cloud": "cursor-cloud",
		"devin-cloud":  "devin-cloud",
	}
	for in, want := range cases {
		got, err := AdapterForModelFamily(in)
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if got != want {
			t.Fatalf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestUnknownModelFamilyFailsClosed(t *testing.T) {
	if _, err := AdapterForModelFamily("mystery"); err == nil {
		t.Fatal("expected unknown model family error")
	}
}
