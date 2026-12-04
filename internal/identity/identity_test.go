package identity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMintVerifyAndAntiSpoofing(t *testing.T) {
	store := NewStore(t.TempDir())
	fixedNow := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)

	rec, token, err := store.Mint(MintOptions{
		Kind:          "ephemeral",
		Roles:         []string{"builder", "reviewer", "builder"},
		Harness:       "claude",
		Profile:       "gateway",
		CWD:           t.TempDir(),
		Meta:          map[string]any{"task": "pr-42"},
		RootPID:       os.Getpid(),
		HerdrTerminal: "t7a",
		Now:           func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("Mint failed: %v", err)
	}
	if !strings.HasPrefix(rec.ID, "eph_") {
		t.Fatalf("expected eph_ prefix, got %q", rec.ID)
	}
	if len(rec.Roles) != 2 || rec.Roles[0] != "builder" || rec.Roles[1] != "reviewer" {
		t.Fatalf("unexpected deduped roles: %+v", rec.Roles)
	}
	if len(token) != 64 {
		t.Fatalf("expected 64-char hex token, got len=%d", len(token))
	}

	// Ensure raw token is NEVER persisted on disk.
	rawBytes, err := os.ReadFile(store.identityPath(rec.ID))
	if err != nil {
		t.Fatalf("read identity file: %v", err)
	}
	if strings.Contains(string(rawBytes), token) {
		t.Fatalf("raw secret token leaked to disk!")
	}
	st, err := os.Stat(store.identityPath(rec.ID))
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", perm)
	}

	// Valid verify (same PID + matching Herdr terminal).
	vrec, err := store.Verify(rec.ID, token, VerifyOptions{
		CallerPID:     os.Getpid(),
		HerdrTerminal: "t7a",
	})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if vrec.ID != rec.ID {
		t.Fatalf("Verify returned wrong id: %q", vrec.ID)
	}

	// Wrong token must fail closed.
	if _, err := store.Verify(rec.ID, strings.Repeat("a", 64), VerifyOptions{CallerPID: os.Getpid(), HerdrTerminal: "t7a"}); err == nil {
		t.Fatalf("expected wrong token to fail verification")
	}

	// Path traversal ID must fail closed.
	if _, err := store.Verify("../evil", token, VerifyOptions{SkipPIDCheck: true}); err == nil {
		t.Fatalf("expected invalid/traversal ID to fail verification")
	}

	// Mismatched Herdr terminal must fail closed.
	if _, err := store.Verify(rec.ID, token, VerifyOptions{CallerPID: os.Getpid(), HerdrTerminal: "t99"}); err == nil {
		t.Fatalf("expected Herdr terminal mismatch to fail verification")
	}

	// Non-descendant PID (PID 1 is ancestor, NOT descendant of os.Getpid()) must fail closed.
	if _, err := store.Verify(rec.ID, token, VerifyOptions{CallerPID: 1, HerdrTerminal: "t7a"}); err == nil {
		t.Fatalf("expected non-descendant caller PID 1 to fail verification")
	}
}

func TestMetaMutationGuardsAndPersistence(t *testing.T) {
	store := NewStore(t.TempDir())
	rec, token, err := store.Mint(MintOptions{
		Kind:    "persistent",
		Agent:   "tracker",
		Roles:   []string{"pm"},
		Harness: "claude",
		Profile: "gateway",
		Meta:    map[string]any{"hyphae.handle": "tracker"},
		RootPID: os.Getpid(),
	})
	if err != nil {
		t.Fatalf("Mint persistent failed: %v", err)
	}
	if !strings.HasPrefix(rec.ID, "liv_") {
		t.Fatalf("expected liv_ prefix, got %q", rec.ID)
	}

	opts := VerifyOptions{CallerPID: os.Getpid(), SkipHerdrSync: true}

	// Operator-controlled keys must be rejected.
	for _, reserved := range []string{"name", "roles", "target", "harness", "profile", "id", "cwd"} {
		if _, err := store.MetaSet(rec.ID, token, reserved, "hacked", opts); err == nil {
			t.Fatalf("expected reserved key %q to be rejected", reserved)
		}
	}

	// Secret literals must be rejected.
	if _, err := store.MetaSet(rec.ID, token, "notes", "sk-ant-api03-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", opts); err == nil {
		t.Fatalf("expected secret-like literal to be rejected")
	}

	// Set valid metadata and confirm LastInjectSHA invalidation + AgentState sync.
	if err := store.UpdateInjectSHA(rec.ID, token, "abc123", false, opts); err != nil {
		t.Fatalf("UpdateInjectSHA: %v", err)
	}
	updated, err := store.MetaSet(rec.ID, token, "hyphae.tags", []any{"pm", "ops"}, opts)
	if err != nil {
		t.Fatalf("MetaSet failed: %v", err)
	}
	if updated.LastInjectSHA != "" {
		t.Fatalf("expected MetaSet to clear LastInjectSHA, got %q", updated.LastInjectSHA)
	}

	// Re-minting persistent agent preserves agent-mutated meta across restarts.
	rec2, _, err := store.Mint(MintOptions{
		Kind:    "persistent",
		Agent:   "tracker",
		Roles:   []string{"pm", "triage"},
		Harness: "claude",
		Profile: "gateway",
		Meta:    map[string]any{"hyphae.handle": "default-overridden", "new_default": "seeded"},
		RootPID: os.Getpid(),
	})
	if err != nil {
		t.Fatalf("re-Mint persistent failed: %v", err)
	}
	if rec2.Meta["hyphae.handle"] != "tracker" {
		t.Fatalf("expected persisted meta hyphae.handle=tracker, got %v", rec2.Meta["hyphae.handle"])
	}
	if rec2.Meta["new_default"] != "seeded" {
		t.Fatalf("expected new TOML default to seed, got %v", rec2.Meta["new_default"])
	}
	if len(rec2.Roles) != 2 || rec2.Roles[1] != "triage" {
		t.Fatalf("expected operator roles from re-mint to apply, got %+v", rec2.Roles)
	}

	// Unset metadata key works cleanly.
	if _, err := store.MetaUnset(rec.ID, token, "hyphae.tags", opts); err != nil {
		t.Fatalf("MetaUnset failed: %v", err)
	}
}

func TestHookDynamicDocsDedupCompactionAndHandoff(t *testing.T) {
	store := NewStore(t.TempDir())
	repoDir := t.TempDir()
	// Mark repoDir as a git root and create nested cwd.
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	subCWD := filepath.Join(repoDir, "services", "api")
	if err := os.MkdirAll(subCWD, 0o755); err != nil {
		t.Fatal(err)
	}
	roleDoc := filepath.Join(repoDir, "docs", "roles", "builder.md")
	if err := os.MkdirAll(filepath.Dir(roleDoc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(roleDoc, []byte("# Builder Role\nBuild clean code.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agentDoc := filepath.Join(repoDir, "docs", "agents", "worker.md")
	if err := os.MkdirAll(filepath.Dir(agentDoc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentDoc, []byte("# Worker Agent\nOwns builds.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	extraDoc := filepath.Join(repoDir, "NOTES.md")
	if err := os.WriteFile(extraDoc, []byte("# Notes\nExtra context.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec, token, err := store.Mint(MintOptions{
		Kind:     "persistent",
		Agent:    "worker",
		Roles:    []string{"builder"},
		Harness:  "claude",
		Profile:  "gateway",
		CWD:      subCWD,
		DocPaths: []string{"NOTES.md"},
		Meta:     map[string]any{"hyphae.handle": "worker"},
		RootPID:  os.Getpid(),
	})
	if err != nil {
		t.Fatal(err)
	}
	opts := VerifyOptions{CallerPID: os.Getpid(), SkipHerdrSync: true}

	// 1. Unmanaged fast path (empty ID) returns `{}` with no warning.
	out, warn := HandleHook(store, "", "", "claude", "session-start", nil, "", opts)
	if string(out) != "{}" || warn != "" {
		t.Fatalf("expected unmanaged fast-path {}, got %q warn=%q", string(out), warn)
	}

	// 2. SessionStart binds session_id and injects identity + role doc + agent doc + extra doc.
	stdinJSON := []byte(`{"session_id":"sess-abc-123","cwd":"` + subCWD + `","source":"startup"}`)
	out, warn = HandleHook(store, rec.ID, token, "claude", "session-start", stdinJSON, "", opts)
	if warn != "" {
		t.Fatalf("unexpected hook warning: %s", warn)
	}
	var env map[string]any
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("invalid hook JSON: %v\n%s", err, string(out))
	}
	hso := env["hookSpecificOutput"].(map[string]any)
	if hso["hookEventName"] != "SessionStart" {
		t.Fatalf("expected SessionStart, got %v", hso["hookEventName"])
	}
	ctxText := hso["additionalContext"].(string)
	for _, want := range []string{"Livery Identity", "Build clean code.", "Owns builds.", "Extra context.", "hyphae.handle=worker"} {
		if !strings.Contains(ctxText, want) {
			t.Fatalf("expected additionalContext to contain %q, got:\n%s", want, ctxText)
		}
	}
	// Verify session_id was bound on disk.
	verified, err := store.Verify(rec.ID, token, opts)
	if err != nil || verified.SessionID != "sess-abc-123" {
		t.Fatalf("expected bound session_id=sess-abc-123, got %+v err=%v", verified, err)
	}

	// 3. Steady-state UserPromptSubmit deduplicates via SHA-256 and emits `{}` (0 tokens).
	out, warn = HandleHook(store, rec.ID, token, "claude", "user-prompt-submit", stdinJSON, "", opts)
	if string(out) != "{}" || warn != "" {
		t.Fatalf("expected deduped UserPromptSubmit to emit {}, got %q warn=%q", string(out), warn)
	}

	// 4. Editing roleDoc on disk triggers fresh re-injection on next UserPromptSubmit.
	if err := os.WriteFile(roleDoc, []byte("# Builder Role\nBuild clean & tested code.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, warn = HandleHook(store, rec.ID, token, "claude", "user-prompt-submit", stdinJSON, "", opts)
	if warn != "" || !strings.Contains(string(out), "Build clean & tested code.") {
		t.Fatalf("expected edited doc re-injection on UserPromptSubmit, got %q warn=%q", string(out), warn)
	}

	// 5. Compaction SessionStart ALWAYS re-injects even when nothing changed.
	compactJSON := []byte(`{"session_id":"sess-abc-123","cwd":"` + subCWD + `","source":"compact"}`)
	out, warn = HandleHook(store, rec.ID, token, "claude", "session-start", compactJSON, "", opts)
	if warn != "" || !strings.Contains(string(out), "Build clean & tested code.") {
		t.Fatalf("expected compaction SessionStart to always re-inject, got %q warn=%q", string(out), warn)
	}

	// 6. Handoff is injected once and then cleared automatically.
	if _, err := store.WriteHandoff(rec.ID, token, "Finish PR #99 next.", opts); err != nil {
		t.Fatalf("WriteHandoff: %v", err)
	}
	out, warn = HandleHook(store, rec.ID, token, "claude", "user-prompt-submit", stdinJSON, "", opts)
	if warn != "" || !strings.Contains(string(out), "Finish PR #99 next.") {
		t.Fatalf("expected one-shot handoff injection, got %q warn=%q", string(out), warn)
	}
	// Second turn should NOT repeat handoff (cleared).
	p, _, err := store.ReadHandoff(rec.ID, token, false, opts)
	if err != nil || p != "" {
		t.Fatalf("expected pending handoff to be cleared after injection, got path=%q err=%v", p, err)
	}
}

func TestPlainEphemeralSessionBindsSilentlyWithoutPromptNoise(t *testing.T) {
	store := NewStore(t.TempDir())
	rec, token, err := store.Mint(MintOptions{
		Kind:    "ephemeral",
		Harness: "codex",
		Profile: "gateway",
		CWD:     t.TempDir(),
		RootPID: os.Getpid(),
	})
	if err != nil {
		t.Fatal(err)
	}
	opts := VerifyOptions{CallerPID: os.Getpid(), SkipHerdrSync: true}

	// Plain ephemeral (no roles/meta/docs/handoff) binds session_id silently and emits {}.
	out, warn := HandleHook(store, rec.ID, token, "codex", "session-start", []byte(`{"session_id":"codex-01"}`), "", opts)
	if string(out) != "{}" || warn != "" {
		t.Fatalf("expected silent bind for plain ephemeral session, got %q warn=%q", string(out), warn)
	}
	v, err := store.Verify(rec.ID, token, opts)
	if err != nil || v.SessionID != "codex-01" {
		t.Fatalf("expected session_id=codex-01 to be bound, got %+v err=%v", v, err)
	}

	// Once the agent sets metadata via `liv id meta set`, hook begins injecting cleanly.
	if _, err := store.MetaSet(rec.ID, token, "topic", "refactor", opts); err != nil {
		t.Fatal(err)
	}
	out, warn = HandleHook(store, rec.ID, token, "opencode", "pre-invocation", []byte(`{"sessionID":"oc-1"}`), "", opts)
	if warn != "" || !strings.Contains(string(out), "topic=refactor") {
		t.Fatalf("expected opencode envelope after MetaSet, got %q warn=%q", string(out), warn)
	}
}
