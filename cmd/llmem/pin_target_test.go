package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichielDean/LLMem/internal/store"
)

// stubStoreCmd wires a cobra command against the temp store from newTestStoreCmd.
// captureStdout is used directly in each test.

func TestPinCmd_WithTargetWritesPromoteTargetMetadata(t *testing.T) {
	ms := newTestStoreCmd(t)
	ctx := context.Background()
	id, err := ms.Add(ctx, store.AddParams{Type: "stable", Content: "user rule: always lint"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	out := captureStdout(t, func() {
		cmd := pinCmd()
		cmd.SetArgs([]string{id, "--target", "myskill"})
		if executeErr := cmd.Execute(); executeErr != nil {
			t.Fatalf("pin Execute: %v", executeErr)
		}
	})
	if !strings.Contains(out, "Pinned ") || !strings.Contains(out, id) {
		t.Errorf("stdout should confirm pinning, got %q", out)
	}
	m, err := ms.Get(ctx, id, false)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if m.Pinned != true {
		t.Errorf("memory should be pinned")
	}
	if got, ok := m.Metadata[promoteTargetMetaKey].(string); !ok || got != "myskill" {
		t.Errorf("promote_target = %v, want myskill", m.Metadata[promoteTargetMetaKey])
	}
}

func TestPinCmd_WithoutTargetLeavesMetadataUntouched(t *testing.T) {
	ms := newTestStoreCmd(t)
	ctx := context.Background()
	id, err := ms.Add(ctx, store.AddParams{Type: "stable", Content: "no target rule"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	_ = captureStdout(t, func() {
		cmd := pinCmd()
		cmd.SetArgs([]string{id})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("pin Execute: %v", err)
		}
	})
	m, err := ms.Get(ctx, id, false)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if _, present := m.Metadata[promoteTargetMetaKey]; present {
		t.Errorf("flagless pin must not write promote_target, metadata=%v", m.Metadata)
	}
}

func TestPinCmd_InvalidTargetRejected(t *testing.T) {
	for _, target := range []string{"../evil", "a/b", `a\b`} {
		t.Run(target, func(t *testing.T) {
			ms := newTestStoreCmd(t)
			ctx := context.Background()
			id, err := ms.Add(ctx, store.AddParams{Type: "stable", Content: "rule text"})
			if err != nil {
				t.Fatalf("Add: %v", err)
			}
			var errOut error
			_ = captureStdout(t, func() {
				cmd := pinCmd()
				cmd.SetArgs([]string{id, "--target", target})
				errOut = cmd.Execute()
			})
			if errOut == nil || !strings.Contains(errOut.Error(), "invalid target") {
				t.Fatalf("want invalid target error, got %v", errOut)
			}
			m, err := ms.Get(ctx, id, false)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if m.Pinned {
				t.Errorf("invalid target must leave the pin unapplied")
			}
		})
	}
}

func TestPinCmd_TargetWriteFailureIsIdempotent(t *testing.T) {
	ms := newTestStoreCmd(t)
	ctx := context.Background()
	id, err := ms.Add(ctx, store.AddParams{Type: "stable", Content: "rule text"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if ok, err := ms.Pin(ctx, id); err != nil || !ok {
		t.Fatalf("Pin: ok=%v err=%v", ok, err)
	}
	fb := &failingBumper{}
	err = writePinTarget(ctx, fb, "pin", id, "myskill")
	if err == nil || !strings.Contains(err.Error(), "target write") {
		t.Fatalf("want wrapped target write error, got %v", err)
	}
	// The pin itself is retained; a re-run with the same target is idempotent.
	if ok, err := ms.Pin(ctx, id); err != nil || !ok {
		t.Fatalf("re-pin after failed target write: ok=%v err=%v", ok, err)
	}
	err = writePinTarget(ctx, ms, "pin", id, "myskill")
	if err != nil {
		t.Fatalf("re-target should succeed: %v", err)
	}
	m, _ := ms.Get(ctx, id, false)
	if got, ok := m.Metadata[promoteTargetMetaKey].(string); !ok || got != "myskill" {
		t.Errorf("promote_target = %v, want myskill", m.Metadata[promoteTargetMetaKey])
	}
}

func TestAmendCmd_PinTargetAppliesToAllPinnedIDs(t *testing.T) {
	ms := newTestStoreCmd(t)
	ctx := context.Background()
	id1, _ := ms.Add(ctx, store.AddParams{Type: "stable", Content: "rule one"})
	id2, _ := ms.Add(ctx, store.AddParams{Type: "stable", Content: "rule two"})

	var err error
	out := captureStdout(t, func() {
		cmd := amendCmd()
		cmd.SetArgs([]string{"--pin", id1, "--pin", id2, "--pin", "bad-id", "--pin-target", "myskill"})
		err = cmd.Execute()
	})
	if err != nil {
		t.Fatalf("amend Execute: %v", err)
	}
	for _, id := range []string{id1, id2} {
		m, gerr := ms.Get(ctx, id, false)
		if gerr != nil {
			t.Fatalf("Get %s: %v", id, gerr)
		}
		if got, ok := m.Metadata[promoteTargetMetaKey].(string); !ok || got != "myskill" {
			t.Errorf("pin %s promote_target = %v, want myskill", id, m.Metadata[promoteTargetMetaKey])
		}
	}
	if !strings.Contains(out, "Pinned "+id1) || !strings.Contains(out, "Pinned "+id2) {
		t.Errorf("briefing output should confirm both pins, got %q", out)
	}
}

func TestPinTarget_EndToEndPromotesToNamedSkill(t *testing.T) {
	ms := newTestStoreCmd(t)
	ctx := context.Background()
	id := addPinnedPin(t, ms, "COST RULE: batch heavy AI calls", "session", nil)
	if err := ms.UpdateMetadata(ctx, id, map[string]any{"curate_runs": float64(3), promoteTargetMetaKey: "mytarget"}); err != nil {
		t.Fatalf("UpdateMetadata: %v", err)
	}

	skillsDir := t.TempDir()
	out, err := runPromote(t, "--skills-dir", skillsDir)
	if err != nil {
		t.Fatalf("promote Execute: %v (out=%q)", err, out)
	}
	data, rerr := os.ReadFile(filepath.Join(skillsDir, "mytarget", "SKILL.md"))
	if rerr != nil {
		t.Fatalf("promoted skill file missing: %v", rerr)
	}
	if !strings.Contains(string(data), "COST RULE") {
		t.Errorf("skill file should contain the rule, got %q", string(data))
	}
	m, _ := ms.Get(ctx, id, false)
	if m.Metadata["promoted"] != true {
		t.Errorf("promoted marking missing, metadata=%v", m.Metadata)
	}
}
