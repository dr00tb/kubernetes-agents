package github

import (
	"strings"
	"testing"
)

func ptr(s string) *string { return &s }

func TestStripAttribution(t *testing.T) {
	in := "Raises the limit.\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)\n\nCo-Authored-By: Claude <noreply@anthropic.com>"
	if got := StripAttribution(in); got != "Raises the limit." {
		t.Fatalf("got %q", got)
	}
	keep := "Claude Code's cache was full."
	if got := StripAttribution(keep); got != keep {
		t.Fatalf("got %q", got)
	}
}

func TestValidate(t *testing.T) {
	base := strings.Repeat("a", 40)
	prefixes := []string{"apps/", "system/"}
	ok := &PullRequest{Title: "fix(x): y", BaseSHA: base, Files: map[string]*string{"apps/x/values.yaml": ptr("a: 1\n"), "system/y.yaml": nil}}
	if err := Validate(ok, prefixes); err != nil {
		t.Fatal(err)
	}
	for name, pr := range map[string]*PullRequest{
		"outside prefixes": {Title: "t", BaseSHA: base, Files: map[string]*string{".github/workflows/x.yml": ptr("")}},
		"traversal":        {Title: "t", BaseSHA: base, Files: map[string]*string{"apps/../.github/x": ptr("")}},
		"absolute":         {Title: "t", BaseSHA: base, Files: map[string]*string{"/apps/x": ptr("")}},
		"bad sha":          {Title: "t", BaseSHA: "main", Files: map[string]*string{"apps/x": ptr("")}},
		"no title":         {Title: " ", BaseSHA: base, Files: map[string]*string{"apps/x": ptr("")}},
		"no files":         {Title: "t", BaseSHA: base},
		"too big":          {Title: "t", BaseSHA: base, Files: map[string]*string{"apps/x": ptr(strings.Repeat("x", MaxBytes+1))}},
	} {
		if err := Validate(pr, prefixes); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// no prefixes: anything but .github/
	if err := Validate(&PullRequest{Title: "t", BaseSHA: base, Files: map[string]*string{"cmd/x/main.go": ptr("")}}, nil); err != nil {
		t.Errorf("any path: %v", err)
	}
	if err := Validate(&PullRequest{Title: "t", BaseSHA: base, Files: map[string]*string{".github/workflows/ci.yaml": ptr("")}}, nil); err == nil {
		t.Error(".github/ accepted")
	}
}
