package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bowd/livery/internal/identity"
	"github.com/bowd/livery/internal/model"
)

func TestPersistentAgentDirectLifecycleWithoutHerdr(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	stateDir := filepath.Join(tmp, "state")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(filepath.Join(workDir, "docs", "roles"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "docs", "roles", "pm.md"), []byte("# PM Role\nTrack milestones.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	spec := &model.AgentSpec{
		Name:        "planner",
		Description: "Milestone tracker",
		Harness:     "claude",
		CWD:         workDir,
		Roles:       []string{"pm"},
		Args:        []string{"--dangerously-skip-permissions"},
		Meta:        map[string]any{"hyphae.handle": "planner", "team": "core"},
	}
	if _, err := model.WriteAgentSpec(repoDir, spec); err != nil {
		t.Fatalf("WriteAgentSpec: %v", err)
	}

	store := identity.NewStore(stateDir)
	mgr := &Manager{
		RepoRoot: repoDir,
		Store:    store,
		Herdr:    nil, // explicitly verify 100% hc-independent operation!
	}

	// 1. Initial status is stopped
	st, err := mgr.Status(context.Background(), "planner")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.LiveState != "stopped" || !st.Defined {
		t.Fatalf("expected defined stopped agent, got %+v", st)
	}

	// 2. First PrepareExec mints persistent liv_* identity without --resume
	prep1, err := mgr.PrepareExec("planner", ExecOptions{})
	if err != nil {
		t.Fatalf("PrepareExec #1: %v", err)
	}
	if !strings.HasPrefix(prep1.Record.ID, "liv_") {
		t.Fatalf("expected liv_* id, got %q", prep1.Record.ID)
	}
	if prep1.ResumeSessionID != "" {
		t.Fatalf("expected empty initial resume session, got %q", prep1.ResumeSessionID)
	}

	// 3. Simulate Claude SessionStart hook binding session_id + agent mutating meta
	hookIn, _ := json.Marshal(map[string]any{
		"session_id":      "5ce342ff-129e-4a57-a403-4965d015941a",
		"cwd":             workDir,
		"source":          "startup",
		"hook_event_name": "SessionStart",
	})
	out, warn := identity.HandleHook(store, prep1.Record.ID, prep1.RawToken, "claude", "session-start", hookIn, repoDir, identity.VerifyOptions{SkipPIDCheck: true, SkipHerdrSync: true})
	if warn != "" || !strings.Contains(string(out), "# PM Role") {
		t.Fatalf("expected PM Role injection, warn=%q out=%s", warn, string(out))
	}
	if _, err := store.MetaSet(prep1.Record.ID, prep1.RawToken, "status", "triaging-sprint-9", identity.VerifyOptions{SkipPIDCheck: true, SkipHerdrSync: true}); err != nil {
		t.Fatalf("MetaSet: %v", err)
	}

	// 4. Simulate process exited cleanly (clear PID to a dead one) -> Status reports paused with exact session_id
	_, _ = store.UpsertAgentState("planner", func(ag *identity.AgentState) error {
		ag.RootPID = 99999999
		ag.RootProcStart = "dead-start-token"
		return nil
	})
	st2, err := mgr.Status(context.Background(), "planner")
	if err != nil {
		t.Fatalf("Status #2: %v", err)
	}
	if st2.LiveState != "paused" || st2.ActiveSessionID != "5ce342ff-129e-4a57-a403-4965d015941a" {
		t.Fatalf("expected paused with bound session_id, got %+v", st2)
	}

	// 5. Second PrepareExec automatically resumes exact session_id and preserves agent-mutated meta
	prep2, err := mgr.PrepareExec("planner", ExecOptions{})
	if err != nil {
		t.Fatalf("PrepareExec #2: %v", err)
	}
	if prep2.ResumeSessionID != "5ce342ff-129e-4a57-a403-4965d015941a" {
		t.Fatalf("expected auto-resume sid, got %q", prep2.ResumeSessionID)
	}
	gotArgs := strings.Join(prep2.PassArgs, " ")
	if !strings.Contains(gotArgs, "--resume 5ce342ff-129e-4a57-a403-4965d015941a") {
		t.Fatalf("expected --resume in PassArgs, got %q", gotArgs)
	}
	if prep2.Record.Meta["status"] != "triaging-sprint-9" {
		t.Fatalf("expected preserved agent-mutated meta, got %+v", prep2.Record.Meta)
	}

	// 6. Migrate with handoff (--no-start) archives old session & queues one-shot handoff without hc
	_, _ = store.UpsertAgentState("planner", func(ag *identity.AgentState) error {
		ag.RootPID = 0
		ag.RootProcStart = ""
		return nil
	})
	if _, err := mgr.Migrate(context.Background(), "planner", LaunchOptions{
		HandoffContent: "Finished step 1; continue with step 2.",
		NoStart:        true,
	}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	st3, _ := mgr.Status(context.Background(), "planner")
	if st3.LiveState != "stopped" || st3.ActiveSessionID != "" || st3.SessionCount != 1 || st3.PendingHandoff == "" {
		t.Fatalf("unexpected post-migrate status: %+v", st3)
	}

	// 7. Fresh launch after migrate injects handoff once and clears it
	prep3, err := mgr.PrepareExec("planner", ExecOptions{})
	if err != nil {
		t.Fatalf("PrepareExec #3: %v", err)
	}
	if prep3.ResumeSessionID != "" {
		t.Fatalf("expected fresh session after migrate, got resume=%q", prep3.ResumeSessionID)
	}
	out3, warn3 := identity.HandleHook(store, prep3.Record.ID, prep3.RawToken, "claude", "session-start", hookIn, repoDir, identity.VerifyOptions{SkipPIDCheck: true, SkipHerdrSync: true})
	if warn3 != "" || !strings.Contains(string(out3), "Finished step 1; continue with step 2.") {
		t.Fatalf("expected one-shot handoff in SessionStart, warn=%q out=%s", warn3, string(out3))
	}
	st4, _ := mgr.Status(context.Background(), "planner")
	if st4.PendingHandoff != "" {
		t.Fatalf("expected pending_handoff cleared after injection, got %q", st4.PendingHandoff)
	}

	// 8. Direct hc-independent Adopt by explicit harness + session ID
	adoptRes, err := mgr.Adopt(context.Background(), AdoptOptions{
		AsName:    "opsbot",
		Harness:   "codex",
		SessionID: "01a230be-569c-7723-8a8c-0c555beee09a",
		CWD:       workDir,
		Roles:     []string{"ops"},
	})
	if err != nil {
		t.Fatalf("Direct Adopt: %v", err)
	}
	if adoptRes.Mode != "direct-session" || adoptRes.SessionID != "01a230be-569c-7723-8a8c-0c555beee09a" {
		t.Fatalf("unexpected adopt result: %+v", adoptRes)
	}
	opsPrep, err := mgr.PrepareExec("opsbot", ExecOptions{})
	if err != nil {
		t.Fatalf("PrepareExec opsbot: %v", err)
	}
	if got := strings.Join(opsPrep.PassArgs, " "); got != "resume 01a230be-569c-7723-8a8c-0c555beee09a" {
		t.Fatalf("unexpected codex resume args: %q", got)
	}

	// 9. Background deploy without hc returns helpful error pointing to direct mode
	if _, err := mgr.Deploy(context.Background(), "planner", LaunchOptions{Background: true}); err == nil || !strings.Contains(err.Error(), "hc") {
		t.Fatalf("expected clear error when --bg requested without hc, got %v", err)
	}
}

type fakeRuntime struct {
	available  bool
	alive      map[string]bool
	terminals  map[string]bool
	spawned    []SpawnRequest
	sent       []string
	attached   []string
	labels     map[string]map[string]string
	bannerSID  string
	inspectRes *TerminalSnapshot
}

func (f *fakeRuntime) Name() string    { return "herdr" }
func (f *fakeRuntime) Available() bool { return f.available }
func (f *fakeRuntime) SpawnBackground(_ context.Context, req SpawnRequest) (string, error) {
	f.spawned = append(f.spawned, req)
	h := "t99"
	f.alive[h] = true
	f.terminals[h] = true
	return h, nil
}
func (f *fakeRuntime) SendExec(_ context.Context, handle string, execArgv []string) error {
	f.sent = append(f.sent, handle+": "+strings.Join(execArgv, " "))
	f.alive[handle] = true
	return nil
}
func (f *fakeRuntime) Attach(_ context.Context, handle string) error {
	f.attached = append(f.attached, handle)
	return nil
}
func (f *fakeRuntime) IsAlive(_ context.Context, handle string) (bool, bool) {
	return f.alive[handle], f.terminals[handle]
}
func (f *fakeRuntime) SetLabels(_ context.Context, handle string, labels map[string]string) error {
	if f.labels == nil {
		f.labels = map[string]map[string]string{}
	}
	f.labels[handle] = labels
	return nil
}
func (f *fakeRuntime) StopGraceful(_ context.Context, handle, _ string, _, _ bool, _, _ time.Duration) (StopResult, error) {
	f.alive[handle] = false
	return StopResult{Exited: true, TerminalClosed: false, BannerSessionID: f.bannerSID}, nil
}
func (f *fakeRuntime) InspectTerminal(_ context.Context, _ string) (*TerminalSnapshot, error) {
	return f.inspectRes, nil
}

func TestPersistentAgentWithOptionalHerdrAdapter(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	stateDir := filepath.Join(tmp, "state")

	_, err := model.WriteAgentSpec(repoDir, &model.AgentSpec{
		Name:    "tally",
		Harness: "claude",
		CWD:     tmp,
		Roles:   []string{"pm"},
	})
	if err != nil {
		t.Fatal(err)
	}

	fake := &fakeRuntime{
		available: true,
		alive:     map[string]bool{},
		terminals: map[string]bool{},
		bannerSID: "75e626bd-10ec-4508-a603-c7afd12ed1dd",
	}
	mgr := &Manager{
		RepoRoot: repoDir,
		Store:    identity.NewStore(stateDir),
		Herdr:    fake,
		SelfBin:  "liv",
	}

	// 1. Deploy --bg spawns in fake runtime (no token in argv!)
	handle, err := mgr.Deploy(context.Background(), "tally", LaunchOptions{Background: true})
	if err != nil || handle != "t99" {
		t.Fatalf("Deploy --bg: handle=%q err=%v", handle, err)
	}
	if len(fake.spawned) != 1 || strings.Join(fake.spawned[0].ExecArgv, " ") != "liv _agent exec tally" {
		t.Fatalf("unexpected spawn argv: %+v", fake.spawned)
	}

	// 2. SmartConnect attaches when running in Herdr
	if err := mgr.SmartConnect(context.Background(), "tally", LaunchOptions{}); err != nil {
		t.Fatalf("SmartConnect: %v", err)
	}
	if len(fake.attached) != 1 || fake.attached[0] != "t99" {
		t.Fatalf("expected attach to t99, got %+v", fake.attached)
	}

	// 3. Pause stops gracefully and captures exit-banner session_id fallback
	st, err := mgr.Pause(context.Background(), "tally", LaunchOptions{WaitIdle: true})
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if st.LiveState != "paused" || st.ActiveSessionID != "75e626bd-10ec-4508-a603-c7afd12ed1dd" {
		t.Fatalf("unexpected paused status: %+v", st)
	}

	// 4. Resume --bg sends in-place exec into still-open terminal t99
	resHandle, err := mgr.Resume(context.Background(), "tally", LaunchOptions{Background: true})
	if err != nil || resHandle != "t99" {
		t.Fatalf("Resume: handle=%q err=%v", resHandle, err)
	}
	if len(fake.sent) != 1 || !strings.Contains(fake.sent[0], "liv _agent exec tally --resume 75e626bd-10ec-4508-a603-c7afd12ed1dd") {
		t.Fatalf("unexpected in-place send: %+v", fake.sent)
	}

	// 5. In-place Herdr adopt
	fake.terminals["t7"] = true
	fake.alive["t7"] = true
	fake.inspectRes = &TerminalSnapshot{
		Address:   "t7",
		Harness:   "codex",
		Profile:   "gateway",
		CWD:       tmp,
		PID:       1234,
		SessionID: "01a230be-569c-7723-8a8c-0c555beee09a",
	}
	fake.bannerSID = ""
	ad, err := mgr.Adopt(context.Background(), AdoptOptions{
		HerdrAddr: "t7",
		AsName:    "reviewer",
		Roles:     []string{"reviewer"},
	})
	if err != nil {
		t.Fatalf("Adopt t7: %v", err)
	}
	if ad.Mode != "herdr-in-place" || ad.Harness != "codex" || ad.Profile != "gateway" {
		t.Fatalf("unexpected adopt result: %+v", ad)
	}
	if fake.labels["t7"]["livery.agent"] != "reviewer" {
		t.Fatalf("expected livery.agent label set on t7, got %+v", fake.labels["t7"])
	}
}
