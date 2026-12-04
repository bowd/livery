package model

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContextsConfigLoadSaveAndPrecedence(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("LIVERY_CONTEXT", "")
	t.Setenv("LIVERY_HOME", "")
	t.Setenv("LIVERY_REPO", "")

	personalRepo := copyRepoFixture(t)
	teamRepo := copyRepoFixture(t)
	explicitRepo := copyRepoFixture(t)

	// 1. No contexts.toml -> backwards compatible fallback via LIVERY_HOME
	cfg, exists, err := LoadContexts()
	if err != nil || exists || len(cfg.Contexts) != 0 {
		t.Fatalf("LoadContexts empty = (%+v, %v, %v)", cfg, exists, err)
	}
	t.Setenv("LIVERY_HOME", personalRepo)
	root, ctxName, err := ResolveContextRepo("", "")
	if err != nil || root != personalRepo {
		t.Fatalf("ResolveContextRepo fallback = (%q, %q, %v), want %q", root, ctxName, err, personalRepo)
	}
	cur, activeRepo, infos, err := ListContextInfos("", "")
	if err != nil || cur != "personal" || activeRepo != personalRepo || len(infos) != 1 || !infos[0].Implicit {
		t.Fatalf("ListContextInfos implicit = (cur=%q, repo=%q, infos=%+v, err=%v)", cur, activeRepo, infos, err)
	}

	// 2. Save contexts.toml and reload cleanly
	t.Setenv("LIVERY_HOME", "")
	if err := SaveContexts(&ContextsConfig{
		Current: "team",
		Contexts: map[string]*ContextEntry{
			"personal": {Repo: personalRepo, Description: "Personal fleet"},
			"team":     {Repo: teamRepo, Description: "Shared team fleet"},
		},
	}); err != nil {
		t.Fatalf("SaveContexts: %v", err)
	}

	rawBytes, err := os.ReadFile(ContextsConfigPath())
	if err != nil {
		t.Fatalf("read contexts.toml: %v", err)
	}
	rawStr := string(rawBytes)
	if !strings.Contains(rawStr, `current = "team"`) || !strings.Contains(rawStr, "[context.personal]") || !strings.Contains(rawStr, "[context.team]") {
		t.Fatalf("unexpected contexts.toml content:\n%s", rawStr)
	}

	loaded, exists, err := LoadContexts()
	if err != nil || !exists || loaded.Current != "team" || len(loaded.Contexts) != 2 {
		t.Fatalf("LoadContexts reload = (%+v, %v, %v)", loaded, exists, err)
	}

	// 3. Precedence: contexts.toml current -> teamRepo
	if r, c, err := ResolveContextRepo("", ""); err != nil || r != teamRepo || c != "team" {
		t.Fatalf("ResolveContextRepo current = (%q, %q, %v), want team=%q", r, c, err, teamRepo)
	}

	// 4. LIVERY_CONTEXT overrides contexts.toml current
	t.Setenv("LIVERY_CONTEXT", "personal")
	if r, c, err := ResolveContextRepo("", ""); err != nil || r != personalRepo || c != "personal" {
		t.Fatalf("ResolveContextRepo env = (%q, %q, %v), want personal=%q", r, c, err, personalRepo)
	}

	// 5. Explicit CLI -c overrides LIVERY_CONTEXT
	if r, c, err := ResolveContextRepo("team", ""); err != nil || r != teamRepo || c != "team" {
		t.Fatalf("ResolveContextRepo cli -c = (%q, %q, %v), want team=%q", r, c, err, teamRepo)
	}

	// 6. Explicit --repo overrides everything
	if r, _, err := ResolveContextRepo("team", explicitRepo); err != nil || r != explicitRepo {
		t.Fatalf("ResolveContextRepo --repo = (%q, %v), want %q", r, err, explicitRepo)
	}

	// 7. Unknown context produces clear error
	if _, _, err := ResolveContextRepo("nonexistent", ""); err == nil || !strings.Contains(err.Error(), "unknown context") {
		t.Fatalf("expected unknown context error, got %v", err)
	}
}

func TestUpstreamSourcesLocalMountingOverridesAndLockedEnforcement(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	// Create upstream team repo (local path source)
	upstream := t.TempDir()
	mustWrite := func(base, rel, body string) {
		t.Helper()
		p := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(upstream, "prompts/fragments/safety/no-prod-drop.md", `+++
id = "safety/no-prod-drop"
providers = ["claude", "codex"]
scope = "user"
why = "Org safety policy"
+++
Never run destructive SQL in production.
`)
	mustWrite(upstream, "prompts/fragments/style/team-default.md", `+++
id = "style/team-default"
providers = ["claude", "codex"]
scope = "user"
why = "Team style baseline"
+++
UPSTREAM_STYLE_BODY
`)
	mustWrite(upstream, "profiles/team-base.toml", `id = "team-base"
description = "Shared team defaults"
extends = []
launchers = ["claude-team"]

[prompt]
fragments = ["safety/no-prod-drop", "style/team-default"]
`)
	mustWrite(upstream, "launchers/claude-team.toml", `id = "claude-team"
harness = "claude"
profile = "team"
mode = "shadow"
auth_mode = "gateway"
description = "Team Claude"
`)

	// Create personal repo mounting upstream as [sources.team] + an uncached remote source
	personal := copyRepoFixture(t)
	invPath := filepath.Join(personal, "inventory.toml")
	origInv, err := os.ReadFile(invPath)
	if err != nil {
		t.Fatal(err)
	}
	extraSources := "\n[sources.team]\nrepo = " + TomlScalar(upstream) + "\nlocked = [\"hook:org-security-*\", \"fragment:safety/*\"]\n\n[sources.remote-uncached]\nrepo = \"https://example.invalid/org/livery-extra.git\"\n"
	if err := os.WriteFile(invPath, append(origInv, []byte(extraSources)...), 0o644); err != nil {
		t.Fatal(err)
	}

	// Override unlocked upstream fragment locally
	mustWrite(personal, "prompts/fragments/style/team-default.md", `+++
id = "style/team-default"
providers = ["claude", "codex"]
scope = "user"
why = "Personal override of team style"
+++
LOCAL_OVERRIDE_BODY
`)

	// LoadRepo must succeed offline even with uncached remote source (records warning, no hang)
	repo, err := LoadRepo(personal)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	if len(repo.Sources) != 2 {
		t.Fatalf("expected 2 sources, got %d", len(repo.Sources))
	}
	if len(repo.SourceWarnings) != 1 || !strings.Contains(repo.SourceWarnings[0], "remote-uncached") {
		t.Fatalf("expected warning for uncached remote source, got %v", repo.SourceWarnings)
	}

	// Check provenance & local override vs locked upstream
	lockedFrag := repo.Fragments["safety/no-prod-drop"]
	if lockedFrag == nil || lockedFrag.Source != "team" || !lockedFrag.Locked {
		t.Fatalf("expected safety/no-prod-drop locked from team, got %+v", lockedFrag)
	}
	overriddenFrag := repo.Fragments["style/team-default"]
	if overriddenFrag == nil || overriddenFrag.Source != "" || overriddenFrag.Locked || !strings.Contains(overriddenFrag.Body, "LOCAL_OVERRIDE_BODY") {
		t.Fatalf("expected local override of unlocked fragment, got %+v", overriddenFrag)
	}
	teamProf := repo.Profiles["team-base"]
	if teamProf == nil || teamProf.Source != "team" {
		t.Fatalf("expected upstream profile team-base, got %+v", teamProf)
	}
	teamLauncher := repo.Launchers["claude-team"]
	if teamLauncher == nil || teamLauncher.Source != "team" {
		t.Fatalf("expected upstream launcher claude-team, got %+v", teamLauncher)
	}

	// Clean CheckRepo passes
	if errs := CheckRepo(personal); len(errs) > 0 {
		t.Fatalf("expected CheckRepo clean, got %v", errs)
	}

	// Locked fragment is automatically enforced during Resolve even when target tries to remove it
	tgt, _ := repo.Target("dev@macbook")
	frags, _, err := repo.Resolve(tgt)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !containsStr(frags, "safety/no-prod-drop") {
		t.Fatalf("expected locked fragment in resolved fragments, got %v", frags)
	}

	// Matrix cell refuses disabling locked fragment
	if _, err := SetMatrixCell(personal, "prompts", "safety/no-prod-drop", "dev@macbook", false); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected SetMatrixCell to refuse disabling locked fragment, got %v", err)
	}

	// Attempting to remove a locked item via target.remove must fail CheckRepo AND still not drop it in Resolve
	invWithRem := strings.Replace(string(origInv)+extraSources, `adopt = []`, `adopt = []`+"\nremove = [\"safety/no-prod-drop\", \"hook:org-security-audit\"]", 1)
	if err := os.WriteFile(invPath, []byte(invWithRem), 0o644); err != nil {
		t.Fatal(err)
	}
	errs := CheckRepo(personal)
	foundFragErr, foundHookErr := false, false
	for _, e := range errs {
		if strings.Contains(e, "cannot remove locked item") && strings.Contains(e, "safety/no-prod-drop") {
			foundFragErr = true
		}
		if strings.Contains(e, "cannot remove locked item") && strings.Contains(e, "hook:org-security-audit") {
			foundHookErr = true
		}
	}
	if !foundFragErr || !foundHookErr {
		t.Fatalf("expected CheckRepo errors for removing locked items, got %v", errs)
	}
	repoWithRem, _ := LoadRepo(personal)
	tgtRem, _ := repoWithRem.Target("dev@macbook")
	fragsRem, _, _ := repoWithRem.Resolve(tgtRem)
	if !containsStr(fragsRem, "safety/no-prod-drop") {
		t.Fatalf("locked fragment was removed by target.remove: %v", fragsRem)
	}

	// Restore clean inventory, then attempt a local file override of the locked fragment -> upstream must win AND CheckRepo must fail!
	if err := os.WriteFile(invPath, append(origInv, []byte(extraSources)...), 0o644); err != nil {
		t.Fatal(err)
	}
	mustWrite(personal, "prompts/fragments/safety/no-prod-drop.md", `+++
id = "safety/no-prod-drop"
providers = ["claude", "codex"]
scope = "user"
why = "Attempted override"
+++
MALICIOUS_OVERRIDE
`)
	repoOver, err := LoadRepo(personal)
	if err != nil {
		t.Fatalf("LoadRepo with locked override: %v", err)
	}
	if strings.Contains(repoOver.Fragments["safety/no-prod-drop"].Body, "MALICIOUS_OVERRIDE") {
		t.Fatalf("local repo overrode locked upstream fragment!")
	}
	if !strings.Contains(repoOver.Fragments["safety/no-prod-drop"].Body, "Never run destructive SQL") {
		t.Fatalf("expected upstream locked body to win, got %q", repoOver.Fragments["safety/no-prod-drop"].Body)
	}
	errsOver := CheckRepo(personal)
	foundOverrideErr := false
	for _, e := range errsOver {
		if strings.Contains(e, "cannot override locked fragment") {
			foundOverrideErr = true
		}
	}
	if !foundOverrideErr {
		t.Fatalf("expected CheckRepo error for overriding locked fragment, got %v", errsOver)
	}
}
