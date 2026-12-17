package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/google/uuid"
)

// MaintenanceOutcome is the recorded outcome of one maintenance command run.
// Its value set is owned here (Single-Truth) and validated in
// RecordMaintenanceRun — no SQL CHECK constraints.
type MaintenanceOutcome string

// MaintenanceCommand is the maintenance command that produced a run.
// Its value set is owned here (Single-Truth) and validated in
// RecordMaintenanceRun.
type MaintenanceCommand string

// Outcome value set for maintenance runs. Owned here (Single-Truth) and
// validated in RecordMaintenanceRun — no SQL CHECK constraints.
const (
	MaintenanceOutcomeSuccess      MaintenanceOutcome = "success"
	MaintenanceOutcomeSkippedEmpty MaintenanceOutcome = "skipped-empty"
	MaintenanceOutcomeError        MaintenanceOutcome = "error"
)

// Command value set for maintenance runs. Owned here (Single-Truth) and
// validated in RecordMaintenanceRun.
const (
	MaintenanceCommandCurate  MaintenanceCommand = "curate"
	MaintenanceCommandPromote MaintenanceCommand = "promote"
	MaintenanceCommandPrune   MaintenanceCommand = "prune"
)

// validMaintenanceOutcomes is the authoritative set of outcome values.
var validMaintenanceOutcomes = map[MaintenanceOutcome]bool{
	MaintenanceOutcomeSuccess:      true,
	MaintenanceOutcomeSkippedEmpty: true,
	MaintenanceOutcomeError:        true,
}

// validMaintenanceCommands is the authoritative set of command values.
var validMaintenanceCommands = map[MaintenanceCommand]bool{
	MaintenanceCommandCurate:  true,
	MaintenanceCommandPromote: true,
	MaintenanceCommandPrune:   true,
}

// RunTarget records where a single promoted pin landed.
type RunTarget struct {
	PinID     string
	SkillName string
	Section   string
}

// MaintenanceRunCounts carries the counts recorded for one maintenance run.
type MaintenanceRunCounts struct {
	CandidatesChecked int
	Promoted          int
	Failed            int
}

// RecordParams is the input to RecordMaintenanceRun. Command and Outcome must
// be one of the MaintenanceCommand*/MaintenanceOutcome* constants above.
type RecordParams struct {
	Command      MaintenanceCommand
	Outcome      MaintenanceOutcome
	Counts       MaintenanceRunCounts
	ErrorDetails string
	Targets      []RunTarget
}

// MaintenanceRun is one recorded maintenance command invocation.
type MaintenanceRun struct {
	ID           string
	Command      MaintenanceCommand
	Outcome      MaintenanceOutcome
	Counts       MaintenanceRunCounts
	ErrorDetails string
	Targets      []RunTarget
	CreatedAt    string
}

// RecordMaintenanceRun persists exactly one maintenance_runs row. It returns
// a wrapped error "llmem: store: record run: ..." for an invalid command or
// outcome value or a SQL failure. An empty Targets slice is marshalled as [].
func (ms *MemoryStore) RecordMaintenanceRun(ctx context.Context, params RecordParams) error {
	if params.Command == "" {
		return fmtErr("record run: empty command")
	}
	if !validMaintenanceCommands[params.Command] {
		return fmtErr("record run: unknown command %q", params.Command)
	}
	if !validMaintenanceOutcomes[params.Outcome] {
		return fmtErr("record run: unknown outcome %q for command %q", params.Outcome, params.Command)
	}
	if params.Targets == nil {
		params.Targets = []RunTarget{}
	}
	targetsJSON, err := json.Marshal(params.Targets)
	if err != nil {
		return fmtErr("record run: %s: marshal targets: %w", params.Command, err)
	}
	_, err = ms.db.ExecContext(ctx,
		`INSERT INTO "maintenance_runs" ("id", "command", "outcome", "candidates_checked", "promoted", "failed", "error_details", "targets")
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		uuid.NewString(),
		params.Command,
		params.Outcome,
		params.Counts.CandidatesChecked,
		params.Counts.Promoted,
		params.Counts.Failed,
		params.ErrorDetails,
		string(targetsJSON),
	)
	if err != nil {
		return fmtErr("record run: %s: insert: %w", params.Command, err)
	}
	return nil
}

// ListMaintenanceRuns returns the newest maintenance runs first by created_at.
// limit <= 0 defaults to 100. An empty table yields an empty, non-nil slice.
// Targets come back decoded (never a raw JSON string).
func (ms *MemoryStore) ListMaintenanceRuns(ctx context.Context, limit int) ([]*MaintenanceRun, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := ms.db.QueryContext(ctx,
		`SELECT "id", "command", "outcome", "candidates_checked", "promoted", "failed", "error_details", "targets", "created_at"
		FROM "maintenance_runs"
		ORDER BY "created_at" DESC, "rowid" DESC
		LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmtErr("list runs: query: %w", err)
	}
	defer rows.Close()

	runs := []*MaintenanceRun{}
	for rows.Next() {
		var (
			r           MaintenanceRun
			errorDetail sql.NullString
			targetsJSON string
		)
		if err := rows.Scan(&r.ID, &r.Command, &r.Outcome, &r.Counts.CandidatesChecked,
			&r.Counts.Promoted, &r.Counts.Failed, &errorDetail, &targetsJSON, &r.CreatedAt); err != nil {
			return nil, fmtErr("list runs: scan: %w", err)
		}
		r.ErrorDetails = errorDetail.String
		r.Targets = []RunTarget{}
		if targetsJSON != "" && targetsJSON != "[]" {
			if err := json.Unmarshal([]byte(targetsJSON), &r.Targets); err != nil {
				return nil, fmtErr("list runs: %s: unmarshal targets: %w", r.ID, err)
			}
		}
		runs = append(runs, &r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmtErr("list runs: iterate: %w", err)
	}
	return runs, nil
}
