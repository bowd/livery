package fleet

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bowd/livery/internal/skillshare"
)

func TestExtractCommandFilePaths(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want []string
	}{
		{
			name: "quoted bash script with home placeholder",
			cmd:  `bash '{home}/.claude/hooks/example-state.sh' session`,
			want: []string{"~/.claude/hooks/example-state.sh"},
		},
		{
			name: "quoted bash script with absolute path",
			cmd:  `bash '/home/dev/.claude/hooks/example-state.sh' session`,
			want: []string{"/home/dev/.claude/hooks/example-state.sh"},
		},
		{
			name: "direct home binary",
			cmd:  `{home}/.local/bin/hyp hook claude session-start`,
			want: []string{"~/.local/bin/hyp"},
		},
		{
			name: "env wrapper with python script",
			cmd:  `FOO=1 env -u BAR /usr/bin/python3 -u ~/.local/share/hooks/check.py --strict`,
			want: []string{"/usr/bin/python3", "~/.local/share/hooks/check.py"},
		},
		{
			name: "inline bash -c ignored",
			cmd:  `bash -c 'echo /not/a/script.sh'`,
			want: nil,
		},
		{
			name: "explicitly guarded command ignored",
			cmd:  `[ -f '~/.claude/hooks/optional.sh' ] && bash '~/.claude/hooks/optional.sh' session`,
			want: nil,
		},
		{
			name: "bare PATH command ignored",
			cmd:  `npx -y some-mcp-server`,
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractCommandFilePaths(tc.cmd)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("extractCommandFilePaths(%q) = %#v, want %#v", tc.cmd, got, tc.want)
			}
		})
	}
}

func TestPlanTargetPreflightWarnsOnMissingHookAndMCPPaths(t *testing.T) {
	repo, tgt, fakeHome := setupSyncTestTarget(t)
	tgt.SyncIdentityHooks = false // isolate test to explicit catalog hooks/MCP

	// Create one present script and leave the other missing
	presentScript := filepath.Join(fakeHome, ".claude", "hooks", "present.sh")
	if err := os.MkdirAll(filepath.Dir(presentScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(presentScript, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	catCfg := `mode: merge
git_root: root
targets: {}
hooks:
  entries:
    missing-hook:
      bindings:
        claude:
          events:
            SessionStart:
              - hooks:
                  - type: command
                    command: "bash '{home}/.claude/hooks/missing.sh' session"
        codex:
          events:
            SessionStart:
              - hooks:
                  - type: command
                    command: "bash '{home}/.claude/hooks/missing.sh' session"
    present-hook:
      bindings:
        claude:
          events:
            SessionStart:
              - hooks:
                  - type: command
                    command: "bash '{home}/.claude/hooks/present.sh' session"
    guarded-hook:
      bindings:
        claude:
          events:
            SessionStart:
              - hooks:
                  - type: command
                    command: "[ -f '{home}/.claude/hooks/optional.sh' ] && bash '{home}/.claude/hooks/optional.sh'"
mcp:
  servers:
    missing-mcp:
      command: "{home}/.local/bin/nonexistent-mcp"
      targets: []
`
	if err := os.WriteFile(skillshare.CatalogConfigPath(repo.Root), []byte(catCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	tgt.Add = append(tgt.Add, "hook:missing-hook", "hook:present-hook", "hook:guarded-hook", "mcp:missing-mcp")

	tp := PlanTarget(repo, tgt)
	if tp.Error != "" {
		t.Fatalf("PlanTarget error: %s", tp.Error)
	}
	if len(tp.Warnings) != 2 {
		t.Fatalf("expected 2 preflight warnings (missing-hook + missing-mcp), got %d: %+v", len(tp.Warnings), tp.Warnings)
	}
	byName := map[string]PlanWarning{}
	for _, w := range tp.Warnings {
		byName[w.Kind+":"+w.Name] = w
	}
	hw, ok := byName["hook:missing-hook"]
	if !ok || hw.Target != "claude, codex" || !strings.Contains(hw.Message, "missing.sh") {
		t.Fatalf("unexpected hook warning: %+v", hw)
	}
	mw, ok := byName["mcp:missing-mcp"]
	if !ok || !strings.Contains(mw.Message, "nonexistent-mcp") {
		t.Fatalf("unexpected mcp warning: %+v", mw)
	}
	formatted := FormatPlan(tp)
	if !strings.Contains(formatted, "! warn") || !strings.Contains(formatted, "missing.sh") {
		t.Fatalf("expected FormatPlan to render preflight warning:\n%s", formatted)
	}

	// Creating the missing script clears the hook warning on next plan
	missingScript := filepath.Join(fakeHome, ".claude", "hooks", "missing.sh")
	if err := os.WriteFile(missingScript, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tp2 := PlanTarget(repo, tgt)
	if len(tp2.Warnings) != 1 || tp2.Warnings[0].Name != "missing-mcp" {
		t.Fatalf("expected missing-hook warning cleared once file exists, got %+v", tp2.Warnings)
	}
}
