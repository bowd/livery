package identity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

type hookInput struct {
	SessionID      string `json:"session_id"`
	ConversationID string `json:"conversation_id"`
	SessionIDCamel string `json:"sessionID"`
	CWD            string `json:"cwd"`
	Workspace      string `json:"workspace"`
	Directory      string `json:"directory"`
	Source         string `json:"source"`
	HookEventName  string `json:"hook_event_name"`
	Event          string `json:"event"`
}

func (in *hookInput) effectiveSessionID() string {
	for _, s := range []string{in.SessionID, in.ConversationID, in.SessionIDCamel} {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

func (in *hookInput) effectiveCWD() string {
	for _, s := range []string{in.CWD, in.Workspace, in.Directory} {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

// NormalizeHookHarness maps CLI harness aliases to canonical hook harness names.
func NormalizeHookHarness(h string) string {
	switch strings.ToLower(strings.TrimSpace(h)) {
	case "claude", "claude-code":
		return "claude"
	case "codex":
		return "codex"
	case "agy", "antigravity", "antigravity-cli":
		return "agy"
	case "opencode":
		return "opencode"
	default:
		return strings.ToLower(strings.TrimSpace(h))
	}
}

// NormalizeHookEvent maps camelCase and kebab-case hook event names to canonical kebab-case.
func NormalizeHookEvent(ev string) (canon string, wireName string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(ev)) {
	case "session-start", "sessionstart":
		return "session-start", "SessionStart", true
	case "user-prompt-submit", "userpromptsubmit":
		return "user-prompt-submit", "UserPromptSubmit", true
	case "pre-invocation", "preinvocation":
		return "pre-invocation", "PreInvocation", true
	default:
		return "", "", false
	}
}

// HandleHook processes a harness lifecycle hook call:
//  1. Fast-paths to `{}` when LIVERY_IDENTITY_ID is unset.
//  2. Verifies identity token & ancestry (fail-safe to `{}` + warning on mismatch).
//  3. Binds session_id into identity (+ persistent agent) state when present on stdin.
//  4. Dynamically discovers role/agent/handoff docs, dedups via SHA-256 on turn hooks,
//     and emits the harness-specific JSON envelope with additionalContext.
func HandleHook(store *Store, id, token, harness, event string, stdin []byte, repoRoot string, opts VerifyOptions) ([]byte, string) {
	if strings.TrimSpace(id) == "" {
		return []byte("{}"), ""
	}
	canonHarness := NormalizeHookHarness(harness)
	canonEvent, wireEvent, ok := NormalizeHookEvent(event)
	if !ok {
		return []byte("{}"), fmt.Sprintf("unsupported hook event %q", event)
	}
	if store == nil {
		store = NewStore("")
	}

	var in hookInput
	if len(stdin) > 0 {
		_ = json.Unmarshal(stdin, &in)
	}

	rec, err := store.Verify(id, token, opts)
	if err != nil {
		return []byte("{}"), err.Error()
	}

	// Always bind session_id when provided (even for plain ephemeral launches without roles/meta).
	if sid := in.effectiveSessionID(); sid != "" {
		if bound, berr := store.BindSession(id, token, sid, in.effectiveCWD(), opts); berr == nil && bound != nil {
			rec = bound
		}
	}

	// Plain ephemeral sessions without roles, agent name, docs, meta, or handoff stay silent.
	if !rec.HasInjectableContext() {
		return []byte("{}"), ""
	}

	docs := DiscoverDocs(rec, in.effectiveCWD(), repoRoot)
	payload, sha, usedHandoff := BuildInjectionPayload(rec, docs)

	// Deduplicate on per-turn hooks unless content changed or a one-shot handoff is pending.
	if canonEvent != "session-start" && !usedHandoff && sha == rec.LastInjectSHA {
		return []byte("{}"), ""
	}

	_ = store.UpdateInjectSHA(id, token, sha, usedHandoff, opts)

	return formatHookEnvelope(canonHarness, wireEvent, payload), ""
}

func formatHookEnvelope(harness, wireEvent, additionalContext string) []byte {
	var resp any
	switch harness {
	case "opencode":
		resp = map[string]any{
			"additionalContext": additionalContext,
		}
	default:
		// Claude Code, Codex, and Antigravity all accept hookSpecificOutput.additionalContext.
		resp = map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     wireEvent,
				"additionalContext": additionalContext,
			},
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(resp); err != nil {
		return []byte("{}")
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}
