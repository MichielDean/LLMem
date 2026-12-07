-- +goose Up
-- 012_add_maintenance_runs.sql — DDL only
-- One row per maintenance command invocation (curate, promote): outcome,
-- counts, error details, and the target/section each promoted pin landed in.
-- Outcome and command value sets are owned by exported constants in
-- internal/store/run_records.go and validated in RecordMaintenanceRun
-- (application-code validation only — no SQL CHECK, per the 011 lesson).

CREATE TABLE IF NOT EXISTS "maintenance_runs" (
    "id" TEXT PRIMARY KEY,
    "command" TEXT NOT NULL,
    "outcome" TEXT NOT NULL,
    "candidates_checked" INTEGER NOT NULL DEFAULT 0,
    "promoted" INTEGER NOT NULL DEFAULT 0,
    "failed" INTEGER NOT NULL DEFAULT 0,
    "error_details" TEXT,
    "targets" TEXT NOT NULL DEFAULT '[]',
    "created_at" TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS "idx_maintenance_runs_created" ON "maintenance_runs"("created_at");

-- +goose Down
DROP INDEX IF EXISTS "idx_maintenance_runs_created";
DROP TABLE IF EXISTS "maintenance_runs";
