package main

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichielDean/LLMem/internal/store"
)

// dirFiles lists all regular files under dir (recursively, by relative path).
func dirFiles(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			found = append(found, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return found
}

func TestPromoteDryRun(t *testing.T) {
	ms := newTestStoreCmd(t)
	root := t.TempDir()
	id := addPinnedPin(t, ms, "dry run rule always verify output", "src", map[string]any{"curate_runs": float64(3)})

	out, err := runPromote(t, "--dry-run", "--skills-dir", root)
	if err != nil {
		t.Fatalf("promote --dry-run: %v: %s", err, out)
	}
	if !strings.Contains(out, "dry-run: "+id+" -> ") {
		t.Errorf("expected resolved dry-run line for %s, got: %s", id, out)
	}

	// No skill file was written.
	if files := dirFiles(t, root); len(files) != 0 {
		t.Errorf("dry-run must write no skill files, found: %v", files)
	}

	// Pin metadata stays unmarked.
	m, err := ms.Get(context.Background(), id, false)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if m.Metadata["promoted"] == true {
		t.Error("dry-run must not mark the pin promoted")
	}

	// No run row is recorded.
	runs, err := ms.ListMaintenanceRuns(context.Background(), 0)
	if err != nil {
		t.Fatalf("ListMaintenanceRuns: %v", err)
	}
	if len(runs) != 0 {
		t.Errorf("dry-run must record no run row, got %d", len(runs))
	}
}

func TestPromoteDryRun_UnresolvedPrintsIdAndExitsZero(t *testing.T) {
	ms := newTestStoreCmd(t)
	root := t.TempDir()
	id := addPinnedPin(t, ms, "unresolved dry-run rule check the prefix", "src", map[string]any{"curate_runs": float64(3)})
	out, err := runPromote(t, "--dry-run", "--target", "../escape", "--skills-dir", root)
	if err != nil {
		t.Fatalf("dry-run with unresolvable target must exit 0, got %v: %s", err, out)
	}
	if !strings.Contains(out, "dry-run: unresolved: "+id) {
		t.Errorf("expected unresolved dry-run line for %s, got: %s", id, out)
	}
}

func TestPromoteCmd_RecordsRunRow(t *testing.T) {
	ms := newTestStoreCmd(t)
	root := t.TempDir()
	id := addPinnedPin(t, ms, "record row rule keep errors lowercase", "mysource", map[string]any{"curate_runs": float64(3)})

	out, err := runPromote(t, "--target", "myskill", "--skills-dir", root)
	if err != nil {
		t.Fatalf("promote: %v: %s", err, out)
	}

	runs, err := ms.ListMaintenanceRuns(context.Background(), 0)
	if err != nil {
		t.Fatalf("ListMaintenanceRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected exactly 1 run row, got %d", len(runs))
	}
	r := runs[0]
	if r.Command != store.MaintenanceCommandPromote {
		t.Errorf("command = %q", r.Command)
	}
	if r.Outcome != store.MaintenanceOutcomeSuccess {
		t.Errorf("outcome = %q", r.Outcome)
	}
	if r.Counts.Promoted != 1 || r.Counts.CandidatesChecked != 1 || r.Counts.Failed != 0 {
		t.Errorf("counts = %+v", r.Counts)
	}
	if len(r.Targets) != 1 {
		t.Fatalf("expected 1 target, got %+v", r.Targets)
	}
	if r.Targets[0].PinID != id {
		t.Errorf("target pin id = %q, want %q", r.Targets[0].PinID, id)
	}
	if r.Targets[0].SkillName != "myskill" {
		t.Errorf("target skill name = %q", r.Targets[0].SkillName)
	}
	if r.Targets[0].Section != "mysource" {
		t.Errorf("target section = %q (heading comes from the pin source)", r.Targets[0].Section)
	}
}
