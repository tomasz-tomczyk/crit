package prompt_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/prompt"
	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

func TestLookupPrompt_ModeFallback(t *testing.T) {
	prompts := map[string]string{
		"on_finish_unresolved":      "inline:generic",
		"on_finish_unresolved:diff": "inline:diff-specific",
	}
	if v, k := prompt.LookupPrompt(prompts, prompt.HookFinishUnresolved, "diff"); v != "inline:diff-specific" || k != "on_finish_unresolved:diff" {
		t.Fatalf("mode-specific = %q %q", v, k)
	}
	if v, k := prompt.LookupPrompt(prompts, prompt.HookFinishUnresolved, "files"); v != "inline:generic" || k != "on_finish_unresolved" {
		t.Fatalf("fallback = %q %q", v, k)
	}
}

func TestPromptMode(t *testing.T) {
	if got := prompt.PromptMode("live", "git"); got != "live" {
		t.Fatalf("live = %q", got)
	}
	if got := prompt.PromptMode("", "git"); got != "diff" {
		t.Fatalf("git = %q", got)
	}
	if got := prompt.PromptMode("", "plan"); got != "files" {
		t.Fatalf("plan = %q", got)
	}
}

// A mode-specific prompt file wins over the generic one for that mode.
func TestRenderFinish_DiscoveredModeSpecificFile(t *testing.T) {
	dir := t.TempDir()
	promptsDir := filepath.Join(dir, ".crit", "prompts")
	if err := os.MkdirAll(promptsDir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"on_finish_unresolved.md":      "GENERIC",
		"on_finish_unresolved.diff.md": "DIFF TEMPLATE",
	} {
		if err := os.WriteFile(filepath.Join(promptsDir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	ctx := prompt.Context{Mode: "diff", UnresolvedCount: 1, InternalSessionMode: "git"}
	result := prompt.RenderFinish(nil, nil, dir, "", true, ctx)
	if result.Prompt != "DIFF TEMPLATE" {
		t.Fatalf("prompt = %q", result.Prompt)
	}
	if result.Meta == nil || result.Meta.TemplateSource != "project:.crit/prompts/on_finish_unresolved.diff.md" {
		t.Fatalf("meta = %+v", result.Meta)
	}
}

func TestRenderFinish_DiscoveredProjectFile(t *testing.T) {
	dir := t.TempDir()
	promptsDir := filepath.Join(dir, ".crit", "prompts")
	if err := os.MkdirAll(promptsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(promptsDir, "on_finish_unresolved.md"), []byte("AUTO {{.unresolved_count}}"), 0644); err != nil {
		t.Fatal(err)
	}
	ctx := prompt.Context{
		Mode:                "files",
		UnresolvedCount:     2,
		InternalSessionMode: "files",
		Approved:            false,
	}
	result := prompt.RenderFinish(nil, nil, dir, "", true, ctx)
	if result.Prompt != "AUTO 2" {
		t.Fatalf("prompt = %q", result.Prompt)
	}
	if result.Meta == nil || result.Meta.TemplateSource != "project:.crit/prompts/on_finish_unresolved.md" {
		t.Fatalf("meta = %+v", result.Meta)
	}
}

func TestRenderFinish_DefaultUnchanged(t *testing.T) {
	ctx := prompt.Context{
		ReviewPath:             "/tmp/review.json",
		CommentsCmd:            "crit comments --json '/tmp/review.json'",
		NextRoundCmd:           "crit --session abcd",
		Mode:                   "files",
		UnresolvedCount:        2,
		TotalCount:             2,
		CommentsUnresolvedJSON: `[{"id":"c_1","body":"fix"}]`,
		InternalSessionMode:    "files",
		Approved:               false,
	}
	result := prompt.RenderFinish(nil, nil, "", "", false, ctx)
	if !strings.Contains(result.Prompt, "2 unresolved comments") {
		t.Fatalf("prompt: %q", result.Prompt)
	}
	if !strings.Contains(result.Prompt, "fix") {
		t.Fatalf("prompt should embed comments_json: %q", result.Prompt)
	}
	if !strings.Contains(result.Prompt, "Address each comment") {
		t.Fatalf("prompt: %q", result.Prompt)
	}
	if result.Meta == nil || !strings.HasPrefix(result.Meta.TemplateSource, "stock:") {
		t.Fatalf("expected stock meta, got %+v", result.Meta)
	}
}

func TestRenderFinish_StoryUsesUserStoryPromptFirst(t *testing.T) {
	project := map[string]string{
		"on_finish_unresolved":       "inline:GENERIC",
		"on_finish_unresolved:diff":  "inline:DIFF",
		"on_finish_unresolved:story": "inline:STORY {{.unresolved_count}}",
	}
	ctx := prompt.Context{
		Mode:                "story",
		UnresolvedCount:     2,
		InternalSessionMode: "git",
		Approved:            false,
	}
	result := prompt.RenderFinish(nil, project, t.TempDir(), "", true, ctx)
	if result.Prompt != "STORY 2" {
		t.Fatalf("prompt = %q", result.Prompt)
	}
	if result.Meta == nil || result.Meta.Hook != "on_finish_unresolved:story" {
		t.Fatalf("meta = %+v", result.Meta)
	}
}

func TestRenderFinish_StoryUsesStockBeforeGenericUserPrompt(t *testing.T) {
	project := map[string]string{
		"on_finish_unresolved":      "inline:GENERIC",
		"on_finish_unresolved:diff": "inline:DIFF",
	}
	ctx := prompt.Context{
		Mode:                   "story",
		UnresolvedCount:        1,
		CommentsUnresolvedJSON: `[{"id":"c_1","body":"fix"}]`,
		InternalSessionMode:    "git",
		Approved:               false,
	}
	result := prompt.RenderFinish(nil, project, t.TempDir(), "", true, ctx)
	if !strings.Contains(result.Prompt, "story-mode review finished with 1 unresolved comment") {
		t.Fatalf("prompt = %q", result.Prompt)
	}
	if strings.Contains(result.Prompt, "GENERIC") || strings.Contains(result.Prompt, "DIFF") {
		t.Fatalf("story mode must not fall back to generic/diff before stock story: %q", result.Prompt)
	}
	if result.Meta == nil || result.Meta.Hook != "on_finish_unresolved:story" || result.Meta.TemplateSource != "stock:on_finish_unresolved.story.md" {
		t.Fatalf("meta = %+v", result.Meta)
	}
}

func TestRenderFinish_CustomTemplate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "custom.md")
	if err := os.WriteFile(path, []byte("CUSTOM {{.unresolved_count}}"), 0644); err != nil {
		t.Fatal(err)
	}
	project := map[string]string{
		"on_finish_unresolved": "file:" + path,
	}
	ctx := prompt.Context{
		Mode:                "files",
		UnresolvedCount:     3,
		InternalSessionMode: "files",
		Approved:            false,
		NextRoundCmd:        "crit",
	}
	result := prompt.RenderFinish(nil, project, dir, "", true, ctx)
	if !strings.Contains(result.Prompt, "CUSTOM 3") {
		t.Fatalf("rendered: %q", result.Prompt)
	}
	if result.Meta == nil || result.Meta.Hook != "on_finish_unresolved" {
		t.Fatalf("meta: %+v", result.Meta)
	}
}

func TestEvaluateTrust_UntilChange(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	projectDir := t.TempDir()
	projectPrompts := map[string]string{
		"on_finish_approved": "inline:Approved custom",
	}
	hash := prompt.ContentHash(projectPrompts, nil, projectDir)

	st, err := prompt.EvaluateTrust(projectDir, projectPrompts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Untrusted {
		t.Fatal("expected untrusted initially")
	}

	if err := prompt.SaveTrustChoice(projectDir, prompt.TrustUntilChange, hash); err != nil {
		t.Fatal(err)
	}
	st, err = prompt.EvaluateTrust(projectDir, projectPrompts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Untrusted || !st.UseProject {
		t.Fatalf("expected trusted: %+v", st)
	}

	projectPrompts["on_finish_approved"] = "inline:changed"
	st, err = prompt.EvaluateTrust(projectDir, projectPrompts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Untrusted {
		t.Fatal("expected re-block after prompt change")
	}
}

func TestEvaluateTrust_DefaultsIgnoresProject(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	projectDir := t.TempDir()
	projectPrompts := map[string]string{"on_finish_approved": "inline:custom"}
	if err := prompt.SaveTrustChoice(projectDir, prompt.TrustDefaults, ""); err != nil {
		t.Fatal(err)
	}
	st, err := prompt.EvaluateTrust(projectDir, projectPrompts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Untrusted || st.UseProject {
		t.Fatalf("defaults mode: %+v", st)
	}
}

func TestEvaluateTrust_HooksOnlyConfig(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	projectDir := t.TempDir()
	projectHooks := map[string]string{
		"on_finish_approved": "inline:echo approved",
	}

	st, err := prompt.EvaluateTrust(projectDir, nil, projectHooks)
	if err != nil {
		t.Fatal(err)
	}
	if !st.HasProjectPrompts {
		t.Fatal("expected HasProjectPrompts for hooks-only project")
	}
	if !st.Untrusted {
		t.Fatal("expected untrusted initially")
	}
}

func TestEvaluateTrust_HookUntilChangeInvalidatedByDiscoveredScriptEdit(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	projectDir := t.TempDir()
	hooksDir := filepath.Join(projectDir, ".crit", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(hooksDir, "on_finish_approved.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho v1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	hash := prompt.ContentHash(nil, nil, projectDir)
	if err := prompt.SaveTrustChoice(projectDir, prompt.TrustUntilChange, hash); err != nil {
		t.Fatal(err)
	}
	st, err := prompt.EvaluateTrust(projectDir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Untrusted || !st.UseProject {
		t.Fatalf("expected trusted after save: %+v", st)
	}

	if err := os.WriteFile(script, []byte("#!/bin/sh\necho v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err = prompt.EvaluateTrust(projectDir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Untrusted {
		t.Fatal("expected re-block after discovered hook script body change")
	}
}

func TestEvaluateTrust_HookUntilChangeInvalidatedByFileHookEdit(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	projectDir := t.TempDir()
	script := filepath.Join(projectDir, ".crit", "hooks", "custom.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho v1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	projectHooks := map[string]string{
		"on_finish_approved": "file:.crit/hooks/custom.sh",
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".crit.config.json"), []byte(`{"hooks":{"on_finish_approved":"file:.crit/hooks/custom.sh"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	hash := prompt.ContentHash(nil, projectHooks, projectDir)
	if err := prompt.SaveTrustChoice(projectDir, prompt.TrustUntilChange, hash); err != nil {
		t.Fatal(err)
	}
	st, err := prompt.EvaluateTrust(projectDir, nil, projectHooks)
	if err != nil {
		t.Fatal(err)
	}
	if st.Untrusted || !st.UseProject {
		t.Fatalf("expected trusted after save: %+v", st)
	}

	if err := os.WriteFile(script, []byte("#!/bin/sh\necho v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err = prompt.EvaluateTrust(projectDir, nil, projectHooks)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Untrusted {
		t.Fatal("expected re-block after file: hook body change")
	}
}

func TestEvaluateTrust_DiscoveredHookSourcesFilterNonFinishScripts(t *testing.T) {
	projectDir := t.TempDir()
	hooksDir := filepath.Join(projectDir, ".crit", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"foo.sh":                "#!/bin/sh\n",
		"on_finish_approved.sh": "#!/bin/sh\necho ok\n",
		"on_finish_other.txt":   "nope\n",
	} {
		if err := os.WriteFile(filepath.Join(hooksDir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st, err := prompt.EvaluateTrust(projectDir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !st.HasProjectPrompts {
		t.Fatal("expected hooks-only project")
	}
	want := "project:.crit/hooks/on_finish_approved.sh"
	found := false
	for _, src := range st.Sources {
		if src == want {
			found = true
		}
		if strings.Contains(src, "foo.sh") || strings.Contains(src, "other.txt") {
			t.Fatalf("unexpected hook source %q in %v", src, st.Sources)
		}
	}
	if !found {
		t.Fatalf("sources = %v, want %q", st.Sources, want)
	}
}

func TestEvaluateTrust_HookFileSourcesInConfig(t *testing.T) {
	projectDir := t.TempDir()
	script := filepath.Join(projectDir, ".crit", "hooks", "notify.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".crit.config.json"), []byte(`{"hooks":{"on_finish_approved":"file:.crit/hooks/notify.sh"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	projectHooks := map[string]string{"on_finish_approved": "file:.crit/hooks/notify.sh"}

	st, err := prompt.EvaluateTrust(projectDir, nil, projectHooks)
	if err != nil {
		t.Fatal(err)
	}
	hasConfig := false
	hasFile := false
	for _, src := range st.Sources {
		if src == "project:.crit.config.json" {
			hasConfig = true
		}
		if src == "project:.crit/hooks/notify.sh" {
			hasFile = true
		}
	}
	if !hasConfig || !hasFile {
		t.Fatalf("sources = %v, want config + file hook paths", st.Sources)
	}
}

func TestRenderFinish_StockApprovedStates(t *testing.T) {
	testutil.SetHome(t, t.TempDir())
	tests := []struct {
		name       string
		mode       string
		unresolved int
		total      int
		summary    string
		want       []string
		notWant    []string
	}{
		{"no comments", "files", 0, 0, "", []string{"Review approved with no comments"}, []string{"Approved with comments", "Reviewer summary"}},
		{"all resolved", "files", 0, 2, "", []string{"All comments are resolved"}, []string{"Approved with comments"}},
		{"with comments", "files", 1, 1, "", []string{"Approved with comments: make these last changes, then you're done. Don't start another review round.", `"body":"fix"`}, []string{"crit --session"}},
		{"with summary", "files", 0, 0, "Nice work", []string{"Reviewer summary: Nice work"}, nil},
		{"story with comments", "story", 1, 1, "", []string{"Story-mode review approved with comments", "Don't start another review round."}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := prompt.Context{
				Mode:                   tt.mode,
				UnresolvedCount:        tt.unresolved,
				TotalCount:             tt.total,
				CommentsUnresolvedJSON: `[{"id":"c_1","body":"fix"}]`,
				NextRoundCmd:           "crit --session abcd",
				InternalSessionMode:    "files",
				Approved:               true,
				State:                  "approved",
				Summary:                tt.summary,
			}
			result := prompt.RenderFinish(nil, nil, "", "", false, ctx)
			for _, w := range tt.want {
				if !strings.Contains(result.Prompt, w) {
					t.Errorf("prompt %q missing %q", result.Prompt, w)
				}
			}
			for _, w := range tt.notWant {
				if strings.Contains(result.Prompt, w) {
					t.Errorf("prompt %q must not contain %q", result.Prompt, w)
				}
			}
		})
	}
}
