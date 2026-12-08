// Livery Fleet Harnesses: docked sidebar bar + fleet-wide harness updater & stale agent restarter.
// Managed by Livery (`liv apps herdr install-mod`).
//
// Mount modes:
//   1. Docked sidebar bar (`props: { dock: true }`) right above `sidebar-footer`
//   2. Centered dialog overlay (`mod.open:livery-harnesses` / `Cmd+Shift+U` / clicking docked bar)
//   3. Right-side `panel-body` stack child or split pane

import { View, div, image, svg } from "gpui-kit";
import { v_flex, h_flex, ScrollHandle } from "gpui-base";
import {
  exec,
  theme,
  shared,
  setShared,
  openOverlay,
  closeOverlay,
  notify,
  props,
  layout,
  checking,
} from "herdr";

const SHARED_STATE = "liveryHarnesses.state";
const POLL_INTERVAL_MS = 30 * 60 * 1000; // 30 minutes idle check
const ACTIVE_WATCH_MS = 4000; // 4s live refresh while restarts are waiting/running

const HARNESS_META = {
  claude: { label: "Claude", icon: "icons/claude.svg", tint: false },
  codex: { label: "Codex", icon: "icons/codex.svg", tint: false },
  agy: { label: "Antigravity", icon: "icons/antigravity.svg", tint: false },
  opencode: { label: "OpenCode", icon: "icons/opencode.svg", tint: true },
  openclaw: { label: "OpenClaw", icon: "icons/agent.svg", tint: true },
  omp: { label: "OMP", icon: "icons/omp.svg", tint: true },
  pi: { label: "Pi", icon: "icons/pi.svg", tint: true },
  cursor: { label: "Cursor", icon: "icons/cursor.svg", tint: true },
  gemini: { label: "Gemini", icon: "icons/gemini.svg", tint: true },
  amp: { label: "Amp", icon: "icons/amp.svg", tint: false },
  copilot: { label: "Copilot", icon: "icons/copilot.svg", tint: true },
  goose: { label: "Goose", icon: "icons/goose.svg", tint: true },
  crush: { label: "Crush", icon: "icons/crush.svg", tint: true },
  qwen: { label: "Qwen", icon: "icons/agent.svg", tint: true },
  cline: { label: "Cline", icon: "icons/agent.svg", tint: true },
  aider: { label: "Aider", icon: "icons/agent.svg", tint: true },
  grok: { label: "Grok", icon: "icons/grok.svg", tint: true },
  droid: { label: "Droid", icon: "icons/agent.svg", tint: true },
  kiro: { label: "Kiro", icon: "icons/kiro.svg", tint: true },
  kimi: { label: "Kimi", icon: "icons/kimi.svg", tint: true },
  hermes: { label: "Hermes", icon: "icons/hermes.svg", tint: false },
  openharness: { label: "OpenHarness", icon: "icons/agent.svg", tint: true },
  qoder: { label: "Qoder", icon: "icons/qoder.svg", tint: false },
  mastracode: { label: "MastraCode", icon: "icons/mastracode.svg", tint: true },
};

const HARNESS_ORDER = ["agy", "claude", "codex", "opencode", "openclaw"];
function compareHarnessNames(a, b) {
  const ia = HARNESS_ORDER.indexOf(a);
  const ib = HARNESS_ORDER.indexOf(b);
  if (ia >= 0 || ib >= 0) return (ia < 0 ? 99 : ia) - (ib < 0 ? 99 : ib);
  return a.localeCompare(b);
}

function findNode(node, id) {
  if (node?.id === id) return node;
  for (const child of node?.children ?? []) {
    const found = findNode(child, id);
    if (found) return found;
  }
  return null;
}

const isSidebarNarrow = () => (findNode(layout(), "sidebar")?.size?.px ?? Infinity) < 160;

function readState() {
  const s = shared(SHARED_STATE);
  if (!s || typeof s !== "object" || Array.isArray(s)) {
    return { checking: false, updating: false, updatingLabel: "", report: null, lastAction: "", error: "" };
  }
  return s;
}

function patchState(patch) {
  const prev = readState();
  setShared(SHARED_STATE, { ...prev, ...patch });
}

async function runLivJSON(subargs, timeoutMs = 60000) {
  const quoted = subargs
    .map((a) => (/^[A-Za-z0-9_@%+=:,./-]+$/.test(a) ? a : `'${String(a).replace(/'/g, "'\\''")}'`))
    .join(" ");
  const cmd =
    'for b in "$HOME/.local/bin/liv" liv /opt/homebrew/bin/liv /usr/local/bin/liv; do ' +
    'if [ -x "$b" ] || command -v "$b" >/dev/null 2>&1; then exec "$b" ' +
    quoted +
    "; fi; " +
    "done; exit 127";
  const r = await exec("sh", ["-lc", cmd], { timeout: timeoutMs });
  if (r.code !== 0 && !String(r.stdout || "").trim().startsWith("{")) {
    throw new Error(String(r.stderr || r.stdout || `liv exited ${r.code}`).trim());
  }
  return JSON.parse(String(r.stdout || "{}"));
}

async function refreshFleetStatus(force = false) {
  const cur = readState();
  if (cur.checking || cur.updating) return;
  if (!force && cur.report?.checked_at) {
    const age = Date.now() - Date.parse(cur.report.checked_at);
    if (!Number.isNaN(age) && age < 15 * 1000) return;
  }
  patchState({ checking: true, error: "" });
  try {
    const rep = await runLivJSON(["update", "harnesses", "--check", "--json"], 45000);
    patchState({ checking: false, report: rep, error: "" });
  } catch (e) {
    patchState({ checking: false, error: String(e?.message || e || "status check failed") });
  }
}

async function updateFleetHarnesses(targetId, harnessName) {
  const cur = readState();
  if (cur.updating) return;
  const label = targetId
    ? harnessName
      ? `${harnessName} on ${targetId}`
      : targetId
    : "all outdated harnesses";
  patchState({ updating: true, updatingLabel: label, error: "", lastAction: "" });
  try {
    const args = ["update", "harnesses", "--json"];
    if (targetId) args.push("--target", targetId);
    if (harnessName) args.push(harnessName);
    const res = await runLivJSON(args, 300000);
    const n = Number(res.updated_count || 0);
    const f = Number(res.failed_count || 0);
    const summary =
      f > 0
        ? `Updated ${n}, ${f} failed`
        : n > 0
          ? `Updated ${n} harness${n === 1 ? "" : "es"}`
          : "Everything already up to date";
    patchState({
      updating: false,
      updatingLabel: "",
      report: res.after || cur.report,
      lastAction: summary,
      error: f > 0 ? `${f} update(s) failed` : "",
    });
    try {
      notify({ title: "Livery Harnesses", body: summary, level: f > 0 ? "warning" : "info" });
    } catch {}
  } catch (e) {
    const msg = String(e?.message || e || "update failed");
    patchState({ updating: false, updatingLabel: "", error: msg });
    try {
      notify({ title: "Livery Harnesses", body: msg, level: "error" });
    } catch {}
  }
}

async function scheduleAgentRestart(addrOrAll, force) {
  const args = ["agent", "restart", "--detach", "--json"];
  if (force) args.push("--force");
  args.push(addrOrAll);
  try {
    const res = await runLivJSON(args, 30000);
    const n = Number(res.count || 0);
    const modeLabel = force ? "Force restarting" : "Scheduled idle restart for";
    const msg = n > 0 ? `${modeLabel} ${addrOrAll === "all-stale" ? `${n} stale agent${n === 1 ? "" : "s"}` : addrOrAll}` : "No stale agents to restart";
    patchState({ lastAction: msg, error: "" });
    try {
      notify({ title: "Livery Harnesses", body: msg, level: "info" });
    } catch {}
    await refreshFleetStatus(true);
  } catch (e) {
    const msg = String(e?.message || e || "restart failed");
    patchState({ error: msg });
    try {
      notify({ title: "Livery Harnesses", body: msg, level: "error" });
    } catch {}
  }
}

async function cancelAgentRestart(addrOrAll) {
  try {
    await runLivJSON(["agent", "restart", "--cancel", "--json", addrOrAll], 15000);
    patchState({ lastAction: `Canceled restart (${addrOrAll})`, error: "" });
    await refreshFleetStatus(true);
  } catch (e) {
    patchState({ error: String(e?.message || e || "cancel failed") });
  }
}

function openFleetWindow(initialTab = null) {
  openOverlay({
    mod: "livery-harnesses",
    kind: "dialog",
    key: "livery-harnesses",
    width: 560,
    height: 600,
    frame: "none",
    props: initialTab ? { tab: initialTab } : {},
  });
}

function renderHarnessIcon(h, size, color) {
  const meta = HARNESS_META[h] ?? { icon: "icons/agent.svg", tint: true };
  return meta.tint
    ? svg(meta.icon).size(size).flex_none().text_color(color)
    : image(meta.icon).w(size).h(size).flex_none();
}

export default class LiveryHarnesses extends View {
  init(_initialProps, cx) {
    this.scroll = ScrollHandle.new();
    this.isDock = Boolean(props()?.dock || props()?.bar);
    this.showAllAgents = false;

    const rep = readState().report;
    const requestedTab = props()?.tab;
    if (requestedTab === "binaries" || requestedTab === "agents") {
      this.tab = requestedTab;
    } else if (Number(rep?.action_needed ?? 0) === 0 && Number(rep?.stale_agents_count ?? 0) > 0) {
      this.tab = "agents";
    } else {
      this.tab = "binaries";
    }

    if (!checking()) {
      const cur = readState();
      if (cur.checking || cur.updating) {
        patchState({ checking: false, updating: false, updatingLabel: "" });
      }
      refreshFleetStatus(false);
      if (this.isDock) {
        this.schedulePoll(cx);
      } else {
        this.watchScheduledRestarts(cx);
      }
    }
  }

  schedulePoll(cx) {
    const rep = readState().report;
    const delay = Number(rep?.scheduled_restarts_count ?? 0) > 0 ? ACTIVE_WATCH_MS : POLL_INTERVAL_MS;
    cx.timer.after(delay, () => {
      refreshFleetStatus(true);
      this.schedulePoll(cx);
    });
  }

  watchScheduledRestarts(cx) {
    cx.timer.after(ACTIVE_WATCH_MS, () => {
      const rep = readState().report;
      if (Number(rep?.scheduled_restarts_count ?? 0) > 0) {
        refreshFleetStatus(true);
      }
      this.watchScheduledRestarts(cx);
    });
  }

  renderDock() {
    const t = theme();
    const collapsed = isSidebarNarrow();
    const st = readState();
    const rep = st.report;
    const binUpdates = Number(rep?.action_needed ?? 0);
    const staleAgents = Number(rep?.stale_agents_count ?? 0);
    const scheduledCount = Number(rep?.scheduled_restarts_count ?? 0);
    const reachable = Number(rep?.reachable_targets ?? 0);
    const busy = Boolean(st.checking || st.updating);
    const hasAttention = binUpdates > 0 || staleAgents > 0;

    const okColor = t.ansi2 ?? "#3fae6a";
    const warnColor = t.ansi3 ?? "#e3814f";
    const infoColor = t.accent ?? "#5b8def";
    const stop = (_e, cx) => cx.stop_propagation();

    if (collapsed) {
      const tip = st.updating
        ? `Updating ${st.updatingLabel || "harnesses"}…`
        : binUpdates > 0
          ? `Livery: ${binUpdates} harness update${binUpdates === 1 ? "" : "s"}`
          : staleAgents > 0
            ? `Livery: ${staleAgents} running agent${staleAgents === 1 ? "" : "s"} on old harness`
            : `Livery Harnesses: ${reachable} host${reachable === 1 ? "" : "s"} ok`;
      return v_flex()
        .size_full()
        .bg(t.chrome)
        .border_t(1)
        .border_color(t.border)
        .items_center()
        .justify_center()
        .child(
          div()
            .id("livery-dock-rail")
            .relative()
            .size(28)
            .flex()
            .items_center()
            .justify_center()
            .rounded(7)
            .text_color(hasAttention ? warnColor : t.muted)
            .hover((s) => s.bg(t.hover).text_color(t.foreground))
            .cursor_pointer()
            .tooltip(tip)
            .on_mouse_down("left", stop)
            .on_click(() => openFleetWindow(binUpdates === 0 && staleAgents > 0 ? "agents" : "binaries"))
            .child(
              busy || scheduledCount > 0
                ? svg("mods/workspace-chrome/spinner.svg").size(14).text_color(infoColor).spin(900)
                : svg("mods/workspace-chrome/server.svg").size(14)
            )
            .child(
              div()
                .absolute()
                .top(4)
                .right(4)
                .size(6)
                .rounded_full()
                .bg(busy || scheduledCount > 0 ? infoColor : hasAttention ? warnColor : okColor)
            )
        );
    }

    let labelText = "Harnesses";
    if (st.updating) {
      labelText = `Updating ${st.updatingLabel || "fleet"}…`;
    } else if (st.checking && !rep) {
      labelText = "Checking harnesses…";
    } else if (scheduledCount > 0) {
      labelText = `${scheduledCount} waiting idle…`;
    } else if (binUpdates > 0 && staleAgents > 0) {
      labelText = `${binUpdates} upd · ${staleAgents} stale`;
    } else if (binUpdates > 0) {
      labelText = `${binUpdates} harness update${binUpdates === 1 ? "" : "s"}`;
    } else if (staleAgents > 0) {
      labelText = `${staleAgents} stale agent${staleAgents === 1 ? "" : "s"}`;
    } else if (rep) {
      labelText = `Harnesses · ${reachable} ok`;
    }

    return h_flex()
      .size_full()
      .bg(t.chrome)
      .border_t(1)
      .border_color(t.border)
      .px(8)
      .gap(4)
      .items_center()
      .text_size(12.2)
      .child(
        h_flex()
          .id("livery-dock-open")
          .flex_1()
          .min_w(0)
          .h(26)
          .px(8)
          .gap(8)
          .items_center()
          .rounded(7)
          .text_color(hasAttention || scheduledCount > 0 ? t.foreground : t.muted)
          .hover((s) => s.bg(t.hover).text_color(t.foreground))
          .cursor_pointer()
          .on_mouse_down("left", stop)
          .on_click(() => openFleetWindow(binUpdates === 0 && (staleAgents > 0 || scheduledCount > 0) ? "agents" : "binaries"))
          .child(
            busy || scheduledCount > 0
              ? svg("mods/workspace-chrome/spinner.svg").size(12).flex_none().text_color(infoColor).spin(900)
              : div().size(7).flex_none().rounded_full().bg(hasAttention ? warnColor : okColor)
          )
          .child(div().flex_1().min_w(0).truncate().when(hasAttention, (el) => el.font_semibold()).child(labelText))
      )
      .when(binUpdates > 0 && !busy, (el) =>
        el.child(
          div()
            .id("livery-dock-update-all")
            .h(22)
            .px(8)
            .flex_none()
            .flex()
            .items_center()
            .rounded(6)
            .bg(t.accent)
            .text_color("#ffffff")
            .text_size(11.2)
            .font_semibold()
            .cursor_pointer()
            .hover((s) => s.opacity(0.9))
            .on_mouse_down("left", stop)
            .on_click(() => updateFleetHarnesses(null, null))
            .child("Update")
        )
      )
      .when(binUpdates === 0 && staleAgents > 0 && !busy && scheduledCount === 0, (el) =>
        el.child(
          div()
            .id("livery-dock-restart-stale")
            .h(22)
            .px(8)
            .flex_none()
            .flex()
            .items_center()
            .rounded(6)
            .bg(t.raised)
            .border(1)
            .border_color(warnColor)
            .text_color(warnColor)
            .text_size(11.2)
            .font_semibold()
            .cursor_pointer()
            .hover((s) => s.bg(t.hover))
            .on_mouse_down("left", stop)
            .on_click(() => openFleetWindow("agents"))
            .child("Restart")
        )
      )
      .when(!busy, (el) =>
        el.child(
          div()
            .id("livery-dock-refresh")
            .size(24)
            .flex_none()
            .flex()
            .items_center()
            .justify_center()
            .rounded(6)
            .text_color(t.dim)
            .hover((s) => s.bg(t.hover).text_color(t.foreground))
            .cursor_pointer()
            .tooltip("Check harness updates & running agents")
            .on_mouse_down("left", stop)
            .on_click(() => refreshFleetStatus(true))
            .child("↻")
        )
      );
  }

  renderTargetCard(t, tr, busy) {
    const okColor = t.ansi2 ?? "#3fae6a";
    const warnColor = t.ansi3 ?? "#e3814f";
    const errColor = t.ansi1 ?? t.blocked ?? "#d9649a";
    const stop = (_e, cx) => cx.stop_propagation();
    const hostTotalOutdated = Number(tr.outdated_count || 0) + Number(tr.missing_count || 0);
    const hostUpdates =
      typeof tr.updatable_count === "number" ? tr.updatable_count : hostTotalOutdated;
    const hostExtOutdated = Math.max(0, hostTotalOutdated - hostUpdates);
    const sortedHarnesses = [...(tr.harnesses ?? [])].sort((a, b) =>
      compareHarnessNames(a.harness, b.harness)
    );

    return v_flex()
      .id(`target-${tr.target}`)
      .p(10)
      .gap(8)
      .rounded(8)
      .bg(t.raised)
      .border(1)
      .border_color(hostUpdates > 0 ? warnColor : t.border)
      .child(
        h_flex()
          .gap(8)
          .items_center()
          .child(
            svg(`mods/workspace-chrome/${tr.is_local ? "monitor" : "server"}.svg`)
              .size(13)
              .flex_none()
              .text_color(t.muted)
          )
          .child(div().font_semibold().text_size(12.8).text_color(t.foreground).child(tr.target))
          .child(div().text_size(11.5).text_color(t.dim).child(tr.is_local ? "local" : tr.ssh))
          .child(div().flex_1())
          .child(
            hostUpdates > 0
              ? div()
                  .id(`upd-host-${tr.target}`)
                  .h(22)
                  .px(9)
                  .flex()
                  .items_center()
                  .rounded(6)
                  .bg(busy ? t.hover : t.accent)
                  .text_color(busy ? t.dim : "#ffffff")
                  .text_size(11.3)
                  .font_semibold()
                  .when(!busy, (el) =>
                    el
                      .cursor_pointer()
                      .hover((s) => s.opacity(0.9))
                      .on_mouse_down("left", stop)
                      .on_click(() => updateFleetHarnesses(tr.target, null))
                  )
                  .child(`Update (${hostUpdates})`)
              : hostExtOutdated > 0
                ? h_flex()
                    .gap(5)
                    .items_center()
                    .text_size(11.3)
                    .text_color(t.muted)
                    .child(div().size(6).rounded_full().bg(okColor))
                    .child(`Up to date · ${hostExtOutdated} ext`)
                : h_flex()
                    .gap(5)
                    .items_center()
                    .text_size(11.3)
                    .text_color(okColor)
                    .child(div().size(6).rounded_full().bg(okColor))
                    .child("Up to date")
          )
      )
      .child(
        h_flex()
          .gap(6)
          .flex_wrap()
          .children(
            sortedHarnesses.map((hs) => {
              const meta = HARNESS_META[hs.harness] ?? { label: hs.harness };
              const canUpd = hs.can_update !== false;
              const needsAct = hs.status === "outdated" || hs.status === "missing";
              const isDetectedOnly = hs.status === "installed";
              const verText =
                hs.status === "missing"
                  ? `missing → ${hs.latest || "install"}`
                  : hs.status === "outdated"
                    ? `${hs.installed} → ${hs.latest}`
                    : isDetectedOnly
                      ? `${hs.installed || "installed"}`
                      : `${hs.installed || "ok"} ✓`;
              const badgeColor =
                hs.status === "missing"
                  ? errColor
                  : hs.status === "outdated"
                    ? warnColor
                    : isDetectedOnly
                      ? t.muted
                      : okColor;
              const methodLabel = hs.install_method ? ` (${hs.install_method})` : "";
              const chipTip = needsAct
                ? canUpd
                  ? `Click to ${hs.status === "missing" ? "install" : "update"} ${meta.label} on ${tr.target}${methodLabel}`
                  : `${meta.label} ${hs.latest} available — read-only${methodLabel} (${hs.binary || "update externally"})`
                : `${hs.binary || meta.label}${methodLabel}`;

              return h_flex()
                .id(`chip-${tr.target}-${hs.harness}`)
                .h(26)
                .px(8)
                .gap(6)
                .items_center()
                .rounded(6)
                .bg(t.background)
                .border(1)
                .border_color(needsAct ? (canUpd ? badgeColor : t.border) : t.border)
                .text_size(11.6)
                .tooltip(chipTip)
                .when(needsAct && canUpd && !busy, (el) =>
                  el
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover))
                    .on_mouse_down("left", stop)
                    .on_click(() => updateFleetHarnesses(tr.target, hs.harness))
                )
                .child(renderHarnessIcon(hs.harness, 13, t.muted))
                .child(div().text_color(t.foreground).child(meta.label))
                .child(div().text_color(badgeColor).child(verText));
            })
          )
      );
  }

  renderAgentCard(t, ag) {
    const okColor = t.ansi2 ?? "#3fae6a";
    const warnColor = t.ansi3 ?? "#e3814f";
    const errColor = t.ansi1 ?? t.blocked ?? "#d9649a";
    const stop = (_e, cx) => cx.stop_propagation();
    const meta = HARNESS_META[ag.harness] ?? { label: ag.harness };
    const sched = ag.scheduled;
    const isActiveSched = sched && (sched.status === "waiting_idle" || sched.status === "restarting");
    const stateColor =
      ag.state === "working" ? t.accent : ag.state === "blocked" ? errColor : okColor;

    return v_flex()
      .id(`agent-${ag.address}`)
      .p(10)
      .gap(6)
      .rounded(8)
      .bg(t.raised)
      .border(1)
      .border_color(isActiveSched ? t.accent : ag.stale ? warnColor : t.border)
      .child(
        h_flex()
          .gap(7)
          .items_center()
          .child(renderHarnessIcon(ag.harness, 14, t.muted))
          .child(div().font_semibold().text_size(12.6).text_color(t.foreground).truncate().child(ag.where || ag.address))
          .child(div().text_size(11.1).text_color(t.dim).child(ag.address))
          .child(
            h_flex()
              .h(18)
              .px(6)
              .gap(4)
              .items_center()
              .rounded(4)
              .bg(t.background)
              .border(1)
              .border_color(t.border)
              .text_size(10.6)
              .text_color(stateColor)
              .child(div().size(5).rounded_full().bg(stateColor))
              .child(ag.state || "idle")
          )
          .child(div().flex_1())
          .when(isActiveSched, (el) =>
            el
              .child(
                h_flex()
                  .h(22)
                  .px(7)
                  .gap(5)
                  .items_center()
                  .rounded(6)
                  .bg(t.background)
                  .border(1)
                  .border_color(t.accent)
                  .text_size(11)
                  .text_color(t.accent)
                  .child(svg("mods/workspace-chrome/spinner.svg").size(11).text_color(t.accent).spin(900))
                  .child(sched.status === "restarting" ? "Restarting…" : "Waiting idle…")
              )
              .child(
                div()
                  .id(`force-now-${ag.address}`)
                  .h(22)
                  .px(7)
                  .flex()
                  .items_center()
                  .rounded(6)
                  .bg(errColor)
                  .text_color("#ffffff")
                  .text_size(11)
                  .font_semibold()
                  .cursor_pointer()
                  .hover((s) => s.opacity(0.9))
                  .on_mouse_down("left", stop)
                  .on_click(() => scheduleAgentRestart(ag.address, true))
                  .child("Force")
              )
              .child(
                div()
                  .id(`cancel-${ag.address}`)
                  .size(22)
                  .flex()
                  .items_center()
                  .justify_center()
                  .rounded(6)
                  .bg(t.background)
                  .border(1)
                  .border_color(t.border)
                  .text_color(t.muted)
                  .cursor_pointer()
                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                  .tooltip("Cancel scheduled restart")
                  .on_mouse_down("left", stop)
                  .on_click(() => cancelAgentRestart(ag.address))
                  .child("✕")
              )
          )
          .when(!isActiveSched && ag.stale, (el) =>
            el
              .child(
                div()
                  .id(`idle-restart-${ag.address}`)
                  .h(22)
                  .px(8)
                  .flex()
                  .items_center()
                  .rounded(6)
                  .bg(t.accent)
                  .text_color("#ffffff")
                  .text_size(11.1)
                  .font_semibold()
                  .cursor_pointer()
                  .hover((s) => s.opacity(0.9))
                  .tooltip(ag.resume_cmd ? `Wait until idle, then resume:\n${ag.resume_cmd}` : "Wait until agent is idle/done, then exit & resume on updated binary")
                  .on_mouse_down("left", stop)
                  .on_click(() => scheduleAgentRestart(ag.address, false))
                  .child(ag.state === "idle" || ag.state === "done" ? "Restart" : "When idle")
              )
              .child(
                div()
                  .id(`force-restart-${ag.address}`)
                  .h(22)
                  .px(7)
                  .flex()
                  .items_center()
                  .rounded(6)
                  .bg(t.background)
                  .border(1)
                  .border_color(errColor)
                  .text_color(errColor)
                  .text_size(11.1)
                  .font_semibold()
                  .cursor_pointer()
                  .hover((s) => s.bg(t.hover))
                  .tooltip(ag.resume_cmd ? `Interrupt and resume now:\n${ag.resume_cmd}` : "Interrupt current turn and restart immediately with resume")
                  .on_mouse_down("left", stop)
                  .on_click(() => scheduleAgentRestart(ag.address, true))
                  .child("Force")
              )
          )
          .when(!isActiveSched && !ag.stale, (el) =>
            el.child(
              h_flex()
                .gap(5)
                .items_center()
                .text_size(11.2)
                .text_color(okColor)
                .child(div().size(6).rounded_full().bg(okColor))
                .child(ag.running_version || "current")
            )
          )
      )
      .child(
        h_flex()
          .gap(8)
          .items_center()
          .text_size(11.2)
          .child(
            div()
              .text_color(ag.stale ? warnColor : t.muted)
              .child(ag.stale ? `${meta.label}: ${ag.reason || "older binary"}` : `${meta.label} ${ag.running_version || ag.installed_version || ""}`)
          )
          .when(Boolean(ag.title), (el) =>
            el.child(div().flex_1().min_w(0).truncate().text_color(t.dim).child(`· ${ag.title}`))
          )
      );
  }

  renderWindow() {
    const t = theme();
    const st = readState();
    const rep = st.report;
    const busy = Boolean(st.checking || st.updating);
    const binUpdates = Number(rep?.action_needed ?? 0);
    const staleAgentsCount = Number(rep?.stale_agents_count ?? 0);
    const allAgents = rep?.running_agents ?? [];
    const shownAgents = this.showAllAgents ? allAgents : allAgents.filter((a) => a.stale || a.scheduled);
    const overlayId = props()?.overlay ?? null;
    const stop = (_e, cx) => cx.stop_propagation();
    const warnColor = t.ansi3 ?? "#e3814f";
    const errColor = t.ansi1 ?? t.blocked ?? "#d9649a";

    const reachableList = (rep?.targets ?? []).filter((x) => x.reachable);
    const unreachableList = (rep?.targets ?? []).filter((x) => !x.reachable);
    const latestEntries = Object.entries(rep?.latest ?? {})
      .filter(([k]) => k !== "skillshare")
      .sort(([a], [b]) => compareHarnessNames(a, b));

    const tabBtn = (id, label, badgeCount, badgeColor) => {
      const on = this.tab === id;
      return h_flex()
        .id(`tab-${id}`)
        .h(26)
        .px(10)
        .gap(6)
        .items_center()
        .rounded(6)
        .bg(on ? t.selected ?? t.raised : t.chrome)
        .border(1)
        .border_color(on ? t.border : t.chrome)
        .text_size(11.8)
        .text_color(on ? t.foreground : t.muted)
        .when(on, (el) => el.font_semibold())
        .cursor_pointer()
        .hover((s) => s.bg(t.hover).text_color(t.foreground))
        .on_mouse_down("left", stop)
        .on_click((_e, cx) => {
          this.tab = id;
          cx.notify();
        })
        .child(label)
        .when(badgeCount > 0, (el) =>
          el.child(
            div()
              .px(5)
              .h(16)
              .flex()
              .items_center()
              .rounded(8)
              .bg(badgeColor)
              .text_color("#ffffff")
              .text_size(10.2)
              .font_semibold()
              .child(String(badgeCount))
          )
        );
    };

    return v_flex()
      .size_full()
      .overflow_hidden()
      .rounded(10)
      .border(1)
      .border_color(t.border)
      .bg(t.background)
      .text_color(t.foreground)
      .text_size(12.5)
      // Header bar
      .child(
        h_flex()
          .px(14)
          .py(11)
          .gap(8)
          .items_center()
          .bg(t.chrome)
          .border_b(1)
          .border_color(t.border)
          .child(
            v_flex()
              .flex_1()
              .min_w(0)
              .gap(1)
              .child(div().font_semibold().text_size(13.5).child("Livery · Fleet Harnesses"))
              .child(
                div()
                  .text_size(11.2)
                  .text_color(t.muted)
                  .truncate()
                  .child(
                    st.updating
                      ? `Updating ${st.updatingLabel || "harnesses"}…`
                      : st.checking
                        ? "Checking upstream releases, servers & running agents…"
                        : st.lastAction
                          ? st.lastAction
                          : "Installed CLIs & running Herdr agent sessions"
                  )
              )
          )
          .child(
            h_flex()
              .id("btn-check-now")
              .h(26)
              .px(9)
              .gap(5)
              .items_center()
              .rounded(6)
              .bg(t.raised)
              .border(1)
              .border_color(t.border)
              .text_size(11.8)
              .text_color(busy ? t.dim : t.foreground)
              .when(!busy, (el) =>
                el
                  .cursor_pointer()
                  .hover((s) => s.bg(t.hover))
                  .on_mouse_down("left", stop)
                  .on_click(() => refreshFleetStatus(true))
              )
              .child(
                st.checking
                  ? svg("mods/workspace-chrome/spinner.svg").size(12).text_color(t.accent).spin(900)
                  : "↻"
              )
              .child("Check")
          )
          .when(this.tab === "binaries", (el) =>
            el.child(
              h_flex()
                .id("btn-update-all")
                .h(26)
                .px(10)
                .gap(6)
                .items_center()
                .rounded(6)
                .bg(binUpdates > 0 && !busy ? t.accent : t.raised)
                .border(1)
                .border_color(binUpdates > 0 && !busy ? t.accent : t.border)
                .text_size(11.8)
                .font_semibold()
                .text_color(binUpdates > 0 && !busy ? "#ffffff" : t.muted)
                .when(!busy && binUpdates > 0, (el) =>
                  el
                    .cursor_pointer()
                    .hover((s) => s.opacity(0.9))
                    .on_mouse_down("left", stop)
                    .on_click(() => updateFleetHarnesses(null, null))
                )
                .when(st.updating, (el) =>
                  el.child(svg("mods/workspace-chrome/spinner.svg").size(12).text_color(t.accent).spin(900))
                )
                .child(binUpdates > 0 ? `Update All (${binUpdates})` : "All Up to Date")
            )
          )
          .when(Boolean(overlayId), (el) =>
            el.child(
              div()
                .id("btn-close-window")
                .size(26)
                .flex()
                .items_center()
                .justify_center()
                .rounded(6)
                .text_color(t.muted)
                .hover((s) => s.bg(t.hover).text_color(t.foreground))
                .cursor_pointer()
                .on_mouse_down("left", stop)
                .on_click(() => closeOverlay(overlayId))
                .child(svg("mods/pane/close.svg").size(12))
            )
          )
      )
      // Tabs + context strip
      .child(
        h_flex()
          .px(14)
          .py(7)
          .gap(6)
          .items_center()
          .bg(t.chrome)
          .border_b(1)
          .border_color(t.border)
          .child(tabBtn("binaries", "Servers", binUpdates, t.accent))
          .child(tabBtn("agents", "Running Agents", staleAgentsCount, warnColor))
          .child(div().flex_1())
          .when(this.tab === "agents", (el) =>
            el
              .child(
                div()
                  .id("toggle-all-agents")
                  .h(22)
                  .px(7)
                  .flex()
                  .items_center()
                  .rounded(6)
                  .bg(t.raised)
                  .border(1)
                  .border_color(t.border)
                  .text_size(11)
                  .text_color(t.muted)
                  .cursor_pointer()
                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                  .on_mouse_down("left", stop)
                  .on_click((_e, cx) => {
                    this.showAllAgents = !this.showAllAgents;
                    cx.notify();
                  })
                  .child(this.showAllAgents ? `Stale only (${staleAgentsCount})` : `Show all (${allAgents.length})`)
              )
              .when(staleAgentsCount > 0, (el2) =>
                el2
                  .child(
                    div()
                      .id("btn-restart-all-idle")
                      .h(22)
                      .px(8)
                      .flex()
                      .items_center()
                      .rounded(6)
                      .bg(t.accent)
                      .text_color("#ffffff")
                      .text_size(11)
                      .font_semibold()
                      .cursor_pointer()
                      .hover((s) => s.opacity(0.9))
                      .on_mouse_down("left", stop)
                      .on_click(() => scheduleAgentRestart("all-stale", false))
                      .child("Restart Stale When Idle")
                  )
                  .child(
                    div()
                      .id("btn-restart-all-force")
                      .h(22)
                      .px(7)
                      .flex()
                      .items_center()
                      .rounded(6)
                      .bg(t.raised)
                      .border(1)
                      .border_color(errColor)
                      .text_color(errColor)
                      .text_size(11)
                      .font_semibold()
                      .cursor_pointer()
                      .hover((s) => s.bg(t.hover))
                      .on_mouse_down("left", stop)
                      .on_click(() => scheduleAgentRestart("all-stale", true))
                      .child("Force All")
                  )
              )
          )
      )
      // Upstream latest strip (on Binaries tab)
      .when(this.tab === "binaries" && latestEntries.length > 0, (el) =>
        el.child(
          h_flex()
            .px(14)
            .py(6)
            .gap(10)
            .flex_wrap()
            .items_center()
            .bg(t.chrome)
            .border_b(1)
            .border_color(t.border)
            .text_size(11.2)
            .child(div().text_color(t.dim).child("Latest:"))
            .children(
              latestEntries.map(([k, v]) =>
                h_flex()
                  .gap(4)
                  .items_center()
                  .child(renderHarnessIcon(k, 11, t.muted))
                  .child(div().text_color(t.muted).child(`${HARNESS_META[k]?.label ?? k}`))
                  .child(div().text_color(t.foreground).child(v))
              )
            )
        )
      )
      // Error banner
      .when(Boolean(st.error), (el) =>
        el.child(
          div()
            .mx(12)
            .mt(10)
            .px(10)
            .py(7)
            .rounded(6)
            .bg(t.raised)
            .border(1)
            .border_color(errColor)
            .text_size(11.5)
            .text_color(errColor)
            .child(st.error)
        )
      )
      // Body scroll area
      .child(
        v_flex()
          .id("fleet-scroll")
          .flex_1()
          .min_h(0)
          .p(12)
          .gap(8)
          .overflow_y_scrollbar()
          .track_scroll(this.scroll)
          .when(this.tab === "binaries", (el) =>
            el
              .children(reachableList.map((tr) => this.renderTargetCard(t, tr, busy)))
              .when(unreachableList.length > 0, (el2) =>
                el2.child(
                  v_flex()
                    .p(10)
                    .gap(4)
                    .rounded(8)
                    .border(1)
                    .border_color(t.border)
                    .text_size(11.3)
                    .text_color(t.dim)
                    .child(
                      div()
                        .font_semibold()
                        .text_color(t.muted)
                        .child(`Offline / awaiting SSH check (${unreachableList.length})`)
                    )
                    .child(div().child(unreachableList.map((u) => u.target).join(", ")))
                )
              )
          )
          .when(this.tab === "agents", (el) =>
            el
              .when(shownAgents.length === 0, (emptyEl) =>
                emptyEl.child(
                  v_flex()
                    .p(20)
                    .gap(4)
                    .items_center()
                    .rounded(8)
                    .border(1)
                    .border_color(t.border)
                    .text_color(t.muted)
                    .child(div().font_semibold().text_color(t.foreground).child("All running agents are on current binaries"))
                    .child(div().text_size(11.5).child(`${allAgents.length} live Herdr agent session${allAgents.length === 1 ? "" : "s"} checked across connected machines.`))
                )
              )
              .children(shownAgents.map((ag) => this.renderAgentCard(t, ag)))
          )
      );
  }

  render() {
    if (props()?.dock || props()?.bar) {
      return this.renderDock();
    }
    return this.renderWindow();
  }
}
