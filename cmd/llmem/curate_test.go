package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichielDean/LLMem/internal/store"
)

// latestCuratorQueue returns the most recent volatile "curator" queue memory
// written by an in-process llmem curate run, or (nil, nil) when none exists.
func latestCuratorQueue(t *testing.T, ms *store.MemoryStore) (*store.Memory, error) {
	t.Helper()
	mems, err := ms.ListAll(context.Background(), store.ListParams{Type: "volatile"})
	if err != nil {
		t.Fatalf("ListAll volatile: %v", err)
	}
	var found *store.Memory
	for _, m := range mems {
		if m.Source == "curator" && strings.HasPrefix(m.Content, "PROMOTION QUEUE — ") {
			// ListAll orders by updated_at DESC, so the first match is the
			// most recent queue memory.
			found = m
			break
		}
	}
	if found == nil {
		return nil, nil
	}
	return found, nil
}

func TestCurate_QueueTextSystemPromotes(t *testing.T) {
	ms := newTestStoreCmd(t)
	ctx := context.Background()

	id, err := ms.Add(ctx, store.AddParams{Type: "stable", Content: "promotable preference"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := ms.Pin(ctx, id); err != nil {
		t.Fatalf("Pin: %v", err)
	}

	// Threshold is 3 (the curate default): two runs below, the third selects.
	for i := 0; i < 2; i++ {
		runCurate(t)
	}
	qm, err := latestCuratorQueue(t, ms)
	if err != nil {
		t.Fatalf("latestCuratorQueue: %v", err)
	}
	if qm != nil {
		t.Fatalf("runs 1-2 are below the threshold: expected no queue memory yet, got %q", qm.Content)
	}
	runCurate(t)

	qm, err = latestCuratorQueue(t, ms)
	if err != nil {
		t.Fatalf("latestCuratorQueue: %v", err)
	}
	if qm == nil {
		t.Fatalf("run 3 crossed the threshold: expected a queue memory")
	}
	q := qm
	text := q.Content
	lower := strings.ToLower(text)
	// System-side wording, not the old agent-writes-files imperatives.
	if strings.Contains(lower, "auto-promote") || strings.Contains(lower, "tombstone") {
		t.Errorf("queue text still uses old agent-driven wording: %q", text)
	}
	if !strings.Contains(lower, "nightly") || !strings.Contains(lower, "promot") {
		t.Errorf("queue text must name system-side nightly promotion: %q", text)
	}
	// Candidate IDs still listed with ", ".
	if !strings.Contains(text, strings.Join([]string{id}, ", ")) {
		t.Errorf("queue text must list candidate ids joined with \", \": %q", text)
	}
	// Agent's three duties: conflicts, wording checks, target assignment.
	for _, kw := range []string{"conflict", "wording", "target"} {
		if !strings.Contains(lower, kw) {
			t.Errorf("queue text missing agent duty keyword %q: %q", kw, text)
		}
	}
	if !strings.Contains(text, fmt.Sprintf(`--metadata {"promote_target":"<skill>"}`)) {
		t.Errorf("queue text must name the exact promote_target metadata command: %q", text)
	}
}

func TestCurate_QueueConflictAssignment(t *testing.T) {
	ms := newTestStoreCmd(t)
	ctx := context.Background()

	ids := []string{}
	for _, c := range []string{"deploy dashboard at midnight every tuesday", "deploy dashboard at midnight every friday"} {
		id, err := ms.Add(ctx, store.AddParams{Type: "stable", Content: c})
		if err != nil {
			t.Fatalf("Add: %v", err)
		}
		if _, err := ms.Pin(ctx, id); err != nil {
			t.Fatalf("Pin: %v", err)
		}
		ids = append(ids, id)
	}

	conflicts, pairs, err := flagPinConflicts(ctx, ms)
	if err != nil {
		t.Fatalf("flagPinConflicts: %v", err)
	}
	if conflicts != 1 || len(pairs) != 1 {
		t.Fatalf("expected 1 flagged pair, got %d conflicts %v", conflicts, pairs)
	}

	runCurate(t)
	qm, err := latestCuratorQueue(t, ms)
	if err != nil {
		t.Fatalf("latestCuratorQueue: %v", err)
	}
	if qm == nil {
		t.Fatalf("expected a queue memory with the RESOLVE CONFLICTS line")
	}
	q := qm
	text := q.Content
	if !strings.Contains(text, "RESOLVE CONFLICTS (1)") {
		t.Errorf("queue text must carry the RESOLVE CONFLICTS line: %q", text)
	}
	wantPair := ids[0] + " vs " + ids[1]
	if !strings.Contains(text, wantPair) {
		t.Errorf("queue text must include pair %q: %q", wantPair, text)
	}
	for _, guidance := range []string{"supersede the stale one", "keep both if consistent"} {
		if !strings.Contains(text, guidance) {
			t.Errorf("queue text missing conflict guidance %q: %q", guidance, text)
		}
	}
}

func newTestStoreCmd(t *testing.T) *store.MemoryStore {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { dbPath = "" })
	dbPath = filepath.Join(dir, "memory.db")
	ms, err := store.NewMemoryStore(store.StoreConfig{
		DBPath:     dbPath,
		DisableVec: true,
	})
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	for _, typ := range store.DefaultRegisteredTypes() {
		_ = ms.RegisterMemoryType(typ)
	}
	t.Cleanup(func() { ms.Close() })
	return ms
}

func TestTokenOverlap(t *testing.T) {
	if got := tokenOverlap("always write commit messages in present tense", "always write commit messages in present tense"); got < 0.99 {
		t.Errorf("identical strings should overlap ~1.0, got %f", got)
	}
	if got := tokenOverlap("use tabs in go files", "deploy dashboard at midnight"); got > 0.1 {
		t.Errorf("unrelated strings should overlap low, got %f", got)
	}
	if got := tokenOverlap("Use, spaces. NOT tabs!", "use spaces not tabs"); got < 0.9 {
		t.Errorf("punctuation should be stripped, got %f", got)
	}
	if got := tokenOverlap("", "anything"); got != 0 {
		t.Errorf("empty side should give 0, got %f", got)
	}
}

func TestPromotionCandidatesRounds(t *testing.T) {
	// runs counting lives in metadata; verify the bump logic via a fake run sequence
	// using the real store
	ms := newTestStoreCmd(t)
	ctx := context.Background()

	id, _ := ms.Add(ctx, store.AddParams{Type: "stable", Content: "promotable preference"})
	ms.Pin(ctx, id)

	// Run 1+2: below threshold
	for i := 0; i < 2; i++ {
		cands, err := promotionCandidates(ctx, ms, 3)
		if err != nil {
			t.Fatalf("promotionCandidates run %d: %v", i+1, err)
		}
		if len(cands) != 0 {
			t.Fatalf("run %d: expected 0 candidates, got %d", i+1, len(cands))
		}
	}
	// Run 3: crosses threshold
	cands, err := promotionCandidates(ctx, ms, 3)
	if err != nil {
		t.Fatalf("promotionCandidates run 3: %v", err)
	}
	if len(cands) != 1 || cands[0] != id {
		t.Fatalf("run 3: expected candidate %s, got %v", id, cands)
	}
	// After promoted marker: no longer candidate
	if err := ms.UpdateMetadata(ctx, id, map[string]any{"promoted": true}); err != nil {
		t.Fatalf("UpdateMetadata: %v", err)
	}
	cands, err = promotionCandidates(ctx, ms, 3)
	if err != nil {
		t.Fatalf("promotionCandidates after promoted: %v", err)
	}
	if len(cands) != 0 {
		t.Fatalf("promoted pin should not re-candidate, got %v", cands)
	}
}

func TestCurate_BumpThenSelectOrderPreserved(t *testing.T) {
	ms := newTestStoreCmd(t)
	ctx := context.Background()

	ids := []string{}
	for _, c := range []string{"rule alpha one", "rule beta two"} {
		id, err := ms.Add(ctx, store.AddParams{Type: "stable", Content: c})
		if err != nil {
			t.Fatalf("Add: %v", err)
		}
		if _, err := ms.Pin(ctx, id); err != nil {
			t.Fatalf("Pin: %v", err)
		}
		if err := ms.UpdateMetadata(ctx, id, map[string]any{"curate_runs": float64(2)}); err != nil {
			t.Fatalf("seed curate_runs: %v", err)
		}
		ids = append(ids, id)
	}

	// Bump-then-select: bumping the first pin past the threshold must not skew
	// the second pin's check — one curate run selects BOTH pins.
	cands, err := promotionCandidates(ctx, ms, 3)
	if err != nil {
		t.Fatalf("promotionCandidates: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("expected both pins selected, got %v", cands)
	}
	for _, id := range ids {
		m, err := ms.Get(ctx, id, false)
		if err != nil {
			t.Fatalf("Get %s: %v", id, err)
		}
		if v, ok := m.Metadata["curate_runs"].(float64); !ok || int(v) != 3 {
			t.Errorf("pin %s persisted curate_runs = %v, want 3", id, m.Metadata["curate_runs"])
		}
	}

	// promotablePins alone never increments: calling it twice yields identical
	// selection with unchanged metadata.
	pins, err := ms.ListPinned(ctx)
	if err != nil {
		t.Fatalf("ListPinned: %v", err)
	}
	first := selectPromotable(pins, 3)
	second := selectPromotable(pins, 3)
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("selection changed between calls: %d then %d", len(first), len(second))
	}
	for _, id := range ids {
		m, _ := ms.Get(ctx, id, false)
		if v, ok := m.Metadata["curate_runs"].(float64); !ok || int(v) != 3 {
			t.Errorf("promotablePins must not increment: pin %s now runs=%v", id, m.Metadata["curate_runs"])
		}
	}

	// Forced UpdateMetadata failure (bogus store): the pin is still selected on
	// the bumped in-memory count, and the failure is logged (warn-and-continue).
	mem, err := ms.Get(ctx, ids[0], false)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	fb := &failingBumper{}
	bumpPinRounds(ctx, fb, mem)
	if fb.calls != 1 {
		t.Fatalf("bump should attempt a metadata write, calls=%d", fb.calls)
	}
	_, promoted, runs := pinPromotionMeta(mem)
	if promoted || runs != 4 {
		t.Errorf("in-memory bump should persist across write failure: promoted=%v runs=%d", promoted, runs)
	}
	if sel := selectPromotable([]*store.Memory{mem}, 3); len(sel) != 1 {
		t.Errorf("bumped pin must still be selected despite write failure")
	}
	// Store metadata is unchanged because the write failed.
	still, _ := ms.Get(ctx, ids[0], false)
	if v, ok := still.Metadata["curate_runs"].(float64); !ok || int(v) != 3 {
		t.Errorf("store write should have failed, curate_runs=%v", still.Metadata["curate_runs"])
	}

	// Promoted pins are never re-bumped by curate.
	idP, err := ms.Add(ctx, store.AddParams{Type: "stable", Content: "done already"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := ms.Pin(ctx, idP); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	if err := ms.UpdateMetadata(ctx, idP, map[string]any{"promoted": true, "curate_runs": float64(5)}); err != nil {
		t.Fatalf("seed promoted: %v", err)
	}
	if _, err := promotionCandidates(ctx, ms, 3); err != nil {
		t.Fatalf("promotionCandidates: %v", err)
	}
	mP, _ := ms.Get(ctx, idP, false)
	if v, ok := mP.Metadata["curate_runs"].(float64); !ok || int(v) != 5 {
		t.Errorf("promoted pin must not be bumped: curate_runs=%v", mP.Metadata["curate_runs"])
	}
}

// runCurate executes the curate command with the given args, capturing stdout.
func runCurate(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() {
		cmd := curateCmd()
		cmd.SetArgs(args)
		err = cmd.Execute()
	})
	return out, err
}

func TestCurateRecordsRuns(t *testing.T) {
	ctx := context.Background()

	t.Run("empty store records skipped-empty", func(t *testing.T) {
		ms := newTestStoreCmd(t)
		out, err := runCurate(t, "--prune=false")
		if err != nil {
			t.Fatalf("curate: %v: %s", err, out)
		}
		runs, err := ms.ListMaintenanceRuns(ctx, 0)
		if err != nil {
			t.Fatalf("ListMaintenanceRuns: %v", err)
		}
		if len(runs) != 1 {
			t.Fatalf("expected 1 run row, got %d", len(runs))
		}
		if runs[0].Command != store.MaintenanceCommandCurate {
			t.Errorf("command = %q", runs[0].Command)
		}
		if runs[0].Outcome != store.MaintenanceOutcomeSkippedEmpty {
			t.Errorf("outcome = %q, want skipped-empty", runs[0].Outcome)
		}
		if runs[0].Counts != (store.MaintenanceRunCounts{}) {
			t.Errorf("counts = %+v, want zero on an empty store", runs[0].Counts)
		}
	})

	t.Run("candidate store records success with counts", func(t *testing.T) {
		ms := newTestStoreCmd(t)
		addPinnedPin(t, ms, "candidate rule write error messages in lowercase", "src", map[string]any{"curate_runs": float64(3)})
		out, err := runCurate(t, "--prune=false")
		if err != nil {
			t.Fatalf("curate: %v: %s", err, out)
		}
		runs, err := ms.ListMaintenanceRuns(ctx, 0)
		if err != nil {
			t.Fatalf("ListMaintenanceRuns: %v", err)
		}
		if len(runs) != 1 {
			t.Fatalf("expected 1 run row, got %d", len(runs))
		}
		if runs[0].Outcome != store.MaintenanceOutcomeSuccess {
			t.Errorf("outcome = %q, want success", runs[0].Outcome)
		}
		if runs[0].Counts.CandidatesChecked != 1 {
			t.Errorf("candidates_checked = %d, want 1", runs[0].Counts.CandidatesChecked)
		}
		if runs[0].Counts.Promoted != 0 || runs[0].Counts.Failed != 0 {
			t.Errorf("curate emits candidates only; promoted/failed must be 0: %+v", runs[0].Counts)
		}
	})
}

func TestRecordRunHelperErrorPath(t *testing.T) {
	ms := newTestStoreCmd(t)
	runErr := fmt.Errorf("llmem: curate: prune: exploded")
	err := recordRun(ms, &store.RecordParams{Command: store.MaintenanceCommandCurate},
		func() (store.MaintenanceRunCounts, store.MaintenanceOutcome, error) {
			return store.MaintenanceRunCounts{}, store.MaintenanceOutcomeSuccess, runErr
		})
	if err != runErr {
		t.Fatalf("recordRun must return the original error unchanged, got %v", err)
	}
	runs, err := ms.ListMaintenanceRuns(context.Background(), 0)
	if err != nil {
		t.Fatalf("ListMaintenanceRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 error run row, got %d", len(runs))
	}
	if runs[0].Outcome != store.MaintenanceOutcomeError {
		t.Errorf("outcome = %q, want error", runs[0].Outcome)
	}
	if !strings.Contains(runs[0].ErrorDetails, "prune: exploded") {
		t.Errorf("error details = %q", runs[0].ErrorDetails)
	}
}
