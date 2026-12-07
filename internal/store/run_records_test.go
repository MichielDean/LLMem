package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newRunRecordsStore opens a real temp-dir SQLite store for run-record tests.
func newRunRecordsStore(t *testing.T) *MemoryStore {
	t.Helper()
	ms, err := NewMemoryStore(StoreConfig{
		DBPath:     filepath.Join(t.TempDir(), "test_runs.db"),
		DisableVec: true,
	})
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	t.Cleanup(func() { ms.Close() })
	return ms
}

func TestRecordMaintenanceRunValidatesInputs(t *testing.T) {
	ms := newRunRecordsStore(t)
	ctx := context.Background()

	tests := []struct {
		name    string
		params  RecordParams
		wantErr string
	}{
		{
			name:    "empty command rejected",
			params:  RecordParams{Command: "", Outcome: MaintenanceOutcomeSuccess},
			wantErr: "empty command",
		},
		{
			name:    "unknown command rejected",
			params:  RecordParams{Command: "dream", Outcome: MaintenanceOutcomeSuccess},
			wantErr: `unknown command "dream"`,
		},
		{
			name:    "unknown outcome rejected",
			params:  RecordParams{Command: MaintenanceCommandCurate, Outcome: "meh"},
			wantErr: `unknown outcome "meh"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ms.RecordMaintenanceRun(ctx, tc.params)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q should contain %q", err.Error(), tc.wantErr)
			}
			if !strings.HasPrefix(err.Error(), "llmem: store: record run:") {
				t.Errorf("error %q should carry the llmem: store: record run prefix", err.Error())
			}
		})
	}
}

func TestRecordMaintenanceRunRoundTrip(t *testing.T) {
	ms := newRunRecordsStore(t)
	ctx := context.Background()

	err := ms.RecordMaintenanceRun(ctx, RecordParams{
		Command: MaintenanceCommandPromote,
		Outcome: MaintenanceOutcomeSuccess,
		Counts:  MaintenanceRunCounts{CandidatesChecked: 2, Promoted: 1, Failed: 1},
		Targets: []RunTarget{{PinID: "pin-1", SkillName: "myskill", Section: "session-notes"}},
	})
	if err != nil {
		t.Fatalf("RecordMaintenanceRun: %v", err)
	}

	runs, err := ms.ListMaintenanceRuns(ctx, 0)
	if err != nil {
		t.Fatalf("ListMaintenanceRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(runs))
	}
	r := runs[0]
	if r.ID == "" {
		t.Error("expected non-empty run ID")
	}
	if r.Command != MaintenanceCommandPromote {
		t.Errorf("command = %q", r.Command)
	}
	if r.Outcome != MaintenanceOutcomeSuccess {
		t.Errorf("outcome = %q", r.Outcome)
	}
	if r.Counts != (MaintenanceRunCounts{CandidatesChecked: 2, Promoted: 1, Failed: 1}) {
		t.Errorf("counts = %+v", r.Counts)
	}
	if r.ErrorDetails != "" {
		t.Errorf("error details should be empty, got %q", r.ErrorDetails)
	}
	if len(r.Targets) != 1 {
		t.Fatalf("expected 1 decoded target, got %d raw: %v", len(r.Targets), r.Targets)
	}
	if r.Targets[0] != (RunTarget{PinID: "pin-1", SkillName: "myskill", Section: "session-notes"}) {
		t.Errorf("target = %+v", r.Targets[0])
	}
	if _, err := time.Parse("2006-01-02 15:04:05", r.CreatedAt); err != nil {
		t.Errorf("created_at %q is not a sqlite datetime: %v", r.CreatedAt, err)
	}

	// Empty-targets record round-trips as an empty slice, never nil or raw JSON.
	err = ms.RecordMaintenanceRun(ctx, RecordParams{
		Command:      MaintenanceCommandCurate,
		Outcome:      MaintenanceOutcomeError,
		Counts:       MaintenanceRunCounts{},
		ErrorDetails: "llmem: curate: prune: boom",
	})
	if err != nil {
		t.Fatalf("RecordMaintenanceRun: %v", err)
	}
	runs, err = ms.ListMaintenanceRuns(ctx, 100)
	if err != nil {
		t.Fatalf("ListMaintenanceRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(runs))
	}
	newest := runs[0]
	if newest.Command != MaintenanceCommandCurate || newest.Outcome != MaintenanceOutcomeError {
		t.Errorf("expected newest-first curate error row, got %+v", newest)
	}
	if newest.ErrorDetails != "llmem: curate: prune: boom" {
		t.Errorf("error details = %q", newest.ErrorDetails)
	}
	if newest.Targets == nil || len(newest.Targets) != 0 {
		t.Errorf("targets should decode to an empty slice, got %#v", newest.Targets)
	}
}
