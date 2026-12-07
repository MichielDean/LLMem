package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichielDean/LLMem/internal/store"
)

// addPinnedPin adds a pinned stable memory with optional metadata and returns its id.
func addPinnedPin(t *testing.T, ms *store.MemoryStore, content, source string, meta map[string]any) string {
	t.Helper()
	ctx := context.Background()
	if meta == nil {
		meta = map[string]any{}
	}
	id, err := ms.Add(ctx, store.AddParams{
		Type:     "stable",
		Content:  content,
		Source:   source,
		Metadata: meta,
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if ok, err := ms.Pin(ctx, id); err != nil || !ok {
		t.Fatalf("Pin %s: ok=%v err=%v", id, ok, err)
	}
	return id
}

// captureStdout redirects os.Stdout while fn runs and returns its printed output.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	fn()
	w.Close()
	os.Stdout = orig
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	return string(out)
}

// runPromote executes the promote command with the given args, capturing stdout.
func runPromote(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() {
		cmd := promoteCmd()
		cmd.SetArgs(args)
		err = cmd.Execute()
	})
	return out, err
}

func TestPromotablePins_ExcludesPromotedAndBelowThreshold(t *testing.T) {
	ms := newTestStoreCmd(t)
	ctx := context.Background()

	idEligible := addPinnedPin(t, ms, "eligible rule one", "src", map[string]any{"curate_runs": float64(3)})
	idBelow := addPinnedPin(t, ms, "below threshold rule two", "src", map[string]any{"curate_runs": float64(2)})
	idPromoted := addPinnedPin(t, ms, "already promoted rule three", "src", map[string]any{
		"curate_runs": float64(9), "promoted": true,
	})

	pins, err := ms.ListPinned(ctx)
	if err != nil {
		t.Fatalf("ListPinned: %v", err)
	}
	got := selectPromotable(pins, 3)
	if len(got) != 1 {
		t.Fatalf("expected 1 eligible pin, got %d: %v", len(got), got)
	}
	if got[0].ID != idEligible {
		t.Fatalf("expected %s, got %s", idEligible, got[0].ID)
	}
	for _, id := range []string{idBelow, idPromoted} {
		for _, m := range got {
			if m.ID == id {
				t.Errorf("pin %s should be excluded", id)
			}
		}
	}
}

func TestPromoteCmd_ExplicitTargetWins(t *testing.T) {
	ms := newTestStoreCmd(t)
	root := t.TempDir()
	content := "always write error messages in lowercase"
	id := addPinnedPin(t, ms, content, "session-notes", map[string]any{"curate_runs": float64(3)})

	out, err := runPromote(t, "--target", "myskill", "--skills-dir", root)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if !strings.Contains(out, "promoted: "+id) {
		t.Errorf("expected promoted line in output, got: %s", out)
	}

	b, err := os.ReadFile(filepath.Join(root, "myskill", "SKILL.md"))
	if err != nil {
		t.Fatalf("read target skill: %v", err)
	}
	if !strings.Contains(string(b), content) {
		t.Errorf("skill file missing rule text: %s", b)
	}
	if !strings.Contains(string(b), promoteSectionMarker) && !strings.Contains(string(b), "<!-- llmem auto-generated section") {
		t.Errorf("skill file missing auto-generated section marker: %s", b)
	}
	if !strings.Contains(string(b), strings.Replace(promoteSectionMarker, "%s", "session-notes", 1)) {
		t.Errorf("section marker should name the source skill: %s", b)
	}

	m, err := ms.Get(context.Background(), id, false)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if m.Metadata["promoted"] != true {
		t.Errorf("pin not marked promoted: %v", m.Metadata)
	}
}

func TestPromoteCmd_TopicSimilarity(t *testing.T) {
	ms := newTestStoreCmd(t)
	root := t.TempDir()
	content := "commit messages always use present tense imperative"
	id := addPinnedPin(t, ms, content, "src", map[string]any{"curate_runs": float64(3)})

	// Distractor skill with weak overlap, target skill with strong overlap,
	// written in mixed case to verify case-insensitive scanning.
	for skill, body := range map[string]string{
		"editorconfig": "tabs spaces indentation files editor settings",
		"git-workflow": "COMMIT MESSAGES Use present tense imperative. Branch naming and rebase etiquette.",
	} {
		dir := filepath.Join(root, skill)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0644); err != nil {
			t.Fatalf("write skill: %v", err)
		}
	}

	out, err := runPromote(t, "--skills-dir", root)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if !strings.Contains(out, "promoted: "+id) {
		t.Errorf("expected promoted line, got: %s", out)
	}

	b, err := os.ReadFile(filepath.Join(root, "git-workflow", "SKILL.md"))
	if err != nil {
		t.Fatalf("read git-workflow skill: %v", err)
	}
	if !strings.Contains(string(b), content) {
		t.Errorf("best-scoring skill should receive the rule, missing in: %s", b)
	}
	distractor, err := os.ReadFile(filepath.Join(root, "editorconfig", "SKILL.md"))
	if err != nil {
		t.Fatalf("read editorconfig skill: %v", err)
	}
	if strings.Contains(string(distractor), content) {
		t.Errorf("rule must not land in the weak-overlap skill: %s", distractor)
	}
}

func TestPromoteCmd_FallbackGeneratedSkill(t *testing.T) {
	ms := newTestStoreCmd(t)
	root := t.TempDir()
	content := "always label jira ticket ids in commit footers"
	id := addPinnedPin(t, ms, content, "src", map[string]any{"curate_runs": float64(3)})

	// An unrelated skill: topic matching must miss and fall back.
	dir := filepath.Join(root, "kubernetes-ops")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("deploy pods kubectl clusters rollouts"), 0644); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	out, err := runPromote(t, "--skills-dir", root)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if !strings.Contains(out, "promoted: "+id) {
		t.Errorf("fallback always resolves, expected promoted line, got: %s", out)
	}

	b, err := os.ReadFile(filepath.Join(root, "llmem-preferences", "SKILL.md"))
	if err != nil {
		t.Fatalf("generated skill not created: %v", err)
	}
	if !strings.Contains(string(b), content) {
		t.Errorf("generated skill missing rule: %s", b)
	}
	if !strings.Contains(string(b), strings.Replace(promoteSectionMarker, "%s", "src", 1)) {
		t.Errorf("section should be keyed by source skill: %s", b)
	}
}

func TestPromoteCmd_Idempotent(t *testing.T) {
	ms := newTestStoreCmd(t)
	root := t.TempDir()
	content := "always verify before handoff"
	addPinnedPin(t, ms, content, "src", map[string]any{"curate_runs": float64(3)})

	if _, err := runPromote(t, "--skills-dir", root); err != nil {
		t.Fatalf("first promote: %v", err)
	}
	path := filepath.Join(root, "llmem-preferences", "SKILL.md")
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read generated skill: %v", err)
	}

	out, err := runPromote(t, "--skills-dir", root)
	if err != nil {
		t.Fatalf("second promote: %v", err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read generated skill after second run: %v", err)
	}
	if string(first) != string(second) {
		t.Errorf("second run modified the file:\nfirst:  %q\nsecond: %q", first, second)
	}
	if strings.Count(string(second), "<!-- llmem auto-generated section") != 1 {
		t.Errorf("expected exactly one section, got %d", strings.Count(string(second), "<!-- llmem auto-generated section"))
	}
	if strings.Count(string(second), content) != 1 {
		t.Errorf("expected rule text once, got %d", strings.Count(string(second), content))
	}
	if !strings.Contains(out, "nothing to promote") {
		t.Errorf("second run should report nothing promoted, got: %s", out)
	}
}

func TestPromoteCmd_InvalidTargetLeftUnmarked(t *testing.T) {
	ms := newTestStoreCmd(t)
	root := t.TempDir()
	id := addPinnedPin(t, ms, "a rule with a broken target", "src", map[string]any{
		"curate_runs":    float64(3),
		"promote_target": "../escape",
	})

	out, err := runPromote(t, "--skills-dir", root)
	if err != nil {
		t.Fatalf("unresolved pins must not fail the command, got: %v", err)
	}
	if !strings.Contains(out, "unresolved: "+id) {
		t.Errorf("expected unresolved report, got: %s", out)
	}
	m, err := ms.Get(context.Background(), id, false)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if m.Metadata["promoted"] == true {
		t.Errorf("unresolved pin must stay unmarked: %v", m.Metadata)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read skills root: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("invalid target must not write anything, found: %v", entries)
	}
}

func TestPromoteCmd_WritesVerbatim(t *testing.T) {
	ms := newTestStoreCmd(t)
	root := t.TempDir()
	content := "write errors in lowercase — always verify with `git status` ;  keep  double  spaces and trailing dots."
	addPinnedPin(t, ms, content, "src", map[string]any{"curate_runs": float64(3)})

	if _, err := runPromote(t, "--skills-dir", root); err != nil {
		t.Fatalf("promote: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "llmem-preferences", "SKILL.md"))
	if err != nil {
		t.Fatalf("read generated skill: %v", err)
	}
	// strings.Contains operates on raw bytes — a match proves byte-identical text.
	if !strings.Contains(string(b), content) {
		t.Errorf("rule text not byte-identical in file:\nfile:  %q\nrule:  %q", b, content)
	}
	if strings.Contains(string(b), "— always write") || strings.Contains(string(b), "— never") {
		t.Errorf("rule text was reworded: %s", b)
	}
}

func TestWritePromotedRule_SectionsPerSourceSkill(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "llmem-preferences", "SKILL.md")

	if err := writePromotedRule(path, "skill-a", "rule one"); err != nil {
		t.Fatalf("write 1: %v", err)
	}
	if err := writePromotedRule(path, "skill-b", "rule two"); err != nil {
		t.Fatalf("write 2: %v", err)
	}
	b1, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := strings.Count(string(b1), "<!-- llmem auto-generated section"); got != 2 {
		t.Errorf("expected 2 sections, got %d in: %s", got, b1)
	}

	// Re-run appends under the existing section rather than duplicating the heading.
	if err := writePromotedRule(path, "skill-a", "rule three"); err != nil {
		t.Fatalf("write 3: %v", err)
	}
	b2, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := strings.Count(string(b2), "<!-- llmem auto-generated section"); got != 2 {
		t.Errorf("heading duplicated, expected 2 sections, got %d in: %s", got, b2)
	}
	if !strings.Contains(string(b2), "rule three") {
		t.Errorf("new rule not appended: %s", b2)
	}

	// Same rule text again: idempotent no-op.
	before := string(b2)
	if err := writePromotedRule(path, "skill-a", "rule one"); err != nil {
		t.Fatalf("write 4: %v", err)
	}
	b3, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(b3) != before {
		t.Errorf("duplicate rule changed the file:\nbefore: %q\nafter:  %q", before, b3)
	}
}

// failingBumper forces UpdateMetadata failures, simulating a bogus store.
type failingBumper struct{ calls int }

func (f *failingBumper) UpdateMetadata(context.Context, string, map[string]any) error {
	f.calls++
	return errors.New("bogus store: write failed")
}
