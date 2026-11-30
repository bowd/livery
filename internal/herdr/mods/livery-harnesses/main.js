// Livery Fleet Harnesses: docked sidebar bar + fleet-wide harness updater window/panel.
// Managed by Livery (`liv herdr install-mod`).
//
// Mount modes:
//   1. Docked sidebar bar (`props: { dock: true }`) right above `sidebar-footer`
//   2. Floating persistent window (`mod.open:livery-harnesses` / `Cmd+Shift+U` / clicking docked bar)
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
const POLL_INTERVAL_MS = 30 * 60 * 1000; // 30 minutes

const HARNESS_META = {
  claude: { label: "Claude", icon: "icons/claude.svg", tint: false },
  codex: { label: "Codex", icon: "icons/codex.svg", tint: false },
  agy: { label: "Antigravity", icon: "icons/antigravity.svg", tint: false },
  opencode: { label: "OpenCode", icon: "icons/opencode.svg", tint: true },
  openclaw: { label: "OpenClaw", icon: "icons/agent.svg", tint: true },
};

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
  const quoted = subargs.map((a) => (/^[A-Za-z0-9_@%+=:,./-]+$/.test(a) ? a : `'${String(a).replace(/'/g, "'\\''")}'`)).join(" ");
  const cmd =
    'for b in "$HOME/.local/bin/liv" liv /opt/homebrew/bin/liv /usr/local/bin/liv; do ' +
    'if [ -x "$b" ] || command -v "$b" >/dev/null 2>&1; then exec "$b" ' + quoted + "; fi; " +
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
    if (!Number.isNaN(age) && age < 60 * 1000) return;
  }
  patchState({ checking: true, error: "" });
  try {
    const rep = await runLivJSON(["harnesses", "status", "--json"], 45000);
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
    const args = ["harnesses", "update", "--json"];
    if (targetId) args.push("--target", targetId);
    if (harnessName) args.push(harnessName);
    const res = await runLivJSON(args, 300000);
    const n = Number(res.updated_count || 0);
    const f = Number(res.failed_count || 0);
    const summary = f > 0 ? `Updated ${n}, ${f} failed` : n > 0 ? `Updated ${n} harness${n === 1 ? "" : "es"}` : "Everything already up to date";
    patchState({
      updating: false,
      updatingLabel: "",
      report: res.after || cur.report,
      lastAction: summary,
      error: f > 0 ? `${f} update(s) failed` : "",
    });
    try {
      notify({
        title: "Livery Harnesses",
        body: summary,
        level: f > 0 ? "warning" : "info",
      });
    } catch {}
  } catch (e) {
    const msg = String(e?.message || e || "update failed");
    patchState({ updating: false, updatingLabel: "", error: msg });
    try {
      notify({ title: "Livery Harnesses", body: msg, level: "error" });
    } catch {}
  }
}

function openFleetWindow() {
  openOverlay({
    mod: "livery-harnesses",
    kind: "window",
    key: "livery-harnesses",
    width: 540,
    height: 580,
    frame: "none",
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

    if (!checking()) {
      // Clear any stale in-flight flag left in shared storage from a previous app session
      const cur = readState();
      if (cur.checking || cur.updating) {
        patchState({ checking: false, updating: false, updatingLabel: "" });
      }
      refreshFleetStatus(false);
      if (this.isDock) {
        this.schedulePoll(cx);
      }
    }
  }

  schedulePoll(cx) {
    cx.timer.after(POLL_INTERVAL_MS, () => {
      refreshFleetStatus(true);
      this.schedulePoll(cx);
    });
  }

  renderDock() {
    const t = theme();
    const collapsed = isSidebarNarrow();
    const st = readState();
    const rep = st.report;
    const actionCount = Number(rep?.action_needed ?? 0);
    const reachable = Number(rep?.reachable_targets ?? 0);
    const busy = Boolean(st.checking || st.updating);

    const okColor = t.ansi2 ?? "#3fae6a";
    const warnColor = t.ansi3 ?? "#e3814f";
    const stop = (_e, cx) => cx.stop_propagation();

    if (collapsed) {
      const tip = st.updating
        ? `Updating ${st.updatingLabel || "harnesses"}…`
        : actionCount > 0
          ? `Livery: ${actionCount} harness update${actionCount === 1 ? "" : "s"} available (click to open)`
          : `Livery Harnesses: ${reachable} host${reachable === 1 ? "" : "s"} up to date`;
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
            .text_color(actionCount > 0 ? warnColor : t.muted)
            .hover((s) => s.bg(t.hover).text_color(t.foreground))
            .cursor_pointer()
            .tooltip(tip)
            .on_mouse_down("left", stop)
            .on_click(() => openFleetWindow())
            .child(
              busy
                ? svg("mods/workspace-chrome/spinner.svg").size(14).text_color(t.accent).spin(900)
                : svg("mods/workspace-chrome/server.svg").size(14)
            )
            .child(
              div()
                .absolute()
                .top(4)
                .right(4)
                .size(6)
                .rounded_full()
                .bg(busy ? t.accent : actionCount > 0 ? warnColor : okColor)
            )
        );
    }

    const labelText = st.updating
      ? `Updating ${st.updatingLabel || "fleet"}…`
      : st.checking && !rep
        ? "Checking harnesses…"
        : actionCount > 0
          ? `${actionCount} harness update${actionCount === 1 ? "" : "s"}`
          : rep
            ? `Harnesses · ${reachable} ok`
            : "Harnesses";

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
          .text_color(actionCount > 0 ? t.foreground : t.muted)
          .hover((s) => s.bg(t.hover).text_color(t.foreground))
          .cursor_pointer()
          .on_mouse_down("left", stop)
          .on_click(() => openFleetWindow())
          .child(
            busy
              ? svg("mods/workspace-chrome/spinner.svg").size(12).flex_none().text_color(t.accent).spin(900)
              : div().size(7).flex_none().rounded_full().bg(actionCount > 0 ? warnColor : okColor)
          )
          .child(div().flex_1().min_w(0).truncate().when(actionCount > 0, (el) => el.font_semibold()).child(labelText))
      )
      .when(actionCount > 0 && !busy, (el) =>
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
            .tooltip("Check harness updates across servers")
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
    const hostUpdates = Number(tr.outdated_count || 0) + Number(tr.missing_count || 0);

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
            (tr.harnesses ?? []).map((hs) => {
              const meta = HARNESS_META[hs.harness] ?? { label: hs.harness };
              const needsAct = hs.status === "outdated" || hs.status === "missing";
              const verText =
                hs.status === "missing"
                  ? `missing → ${hs.latest || "install"}`
                  : hs.status === "outdated"
                    ? `${hs.installed} → ${hs.latest}`
                    : `${hs.installed || "ok"} ✓`;
              const badgeColor =
                hs.status === "missing" ? errColor : hs.status === "outdated" ? warnColor : okColor;

              return h_flex()
                .id(`chip-${tr.target}-${hs.harness}`)
                .h(26)
                .px(8)
                .gap(6)
                .items_center()
                .rounded(6)
                .bg(t.background)
                .border(1)
                .border_color(needsAct ? badgeColor : t.border)
                .text_size(11.6)
                .when(needsAct && !busy, (el) =>
                  el
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover))
                    .tooltip(`Click to ${hs.status === "missing" ? "install" : "update"} ${meta.label} on ${tr.target}`)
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

  renderWindow() {
    const t = theme();
    const st = readState();
    const rep = st.report;
    const busy = Boolean(st.checking || st.updating);
    const actionCount = Number(rep?.action_needed ?? 0);
    const overlayId = props()?.overlay ?? null;
    const stop = (_e, cx) => cx.stop_propagation();

    const reachableList = (rep?.targets ?? []).filter((x) => x.reachable);
    const unreachableList = (rep?.targets ?? []).filter((x) => !x.reachable);
    const latestOrder = ["agy", "claude", "codex", "opencode", "openclaw"];
    const latestEntries = Object.entries(rep?.latest ?? {})
      .filter(([k]) => k !== "skillshare")
      .sort(([a], [b]) => {
        const ia = latestOrder.indexOf(a);
        const ib = latestOrder.indexOf(b);
        return (ia < 0 ? 99 : ia) - (ib < 0 ? 99 : ib);
      });

    return v_flex()
      .size_full()
      .overflow_hidden()
      .rounded(10)
      .border(1)
      .border_color(t.border)
      .bg(t.background)
      .text_color(t.foreground)
      .text_size(12.5)
      // Header bar (draggable when mounted as a Herdr window)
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
                        ? "Checking upstream releases & SSH targets…"
                        : st.lastAction
                          ? st.lastAction
                          : "Installed agent CLIs across local & remote targets"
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
          .child(
            h_flex()
              .id("btn-update-all")
              .h(26)
              .px(10)
              .gap(6)
              .items_center()
              .rounded(6)
              .bg(actionCount > 0 && !busy ? t.accent : t.raised)
              .border(1)
              .border_color(actionCount > 0 && !busy ? t.accent : t.border)
              .text_size(11.8)
              .font_semibold()
              .text_color(actionCount > 0 && !busy ? "#ffffff" : t.muted)
              .when(!busy && actionCount > 0, (el) =>
                el
                  .cursor_pointer()
                  .hover((s) => s.opacity(0.9))
                  .on_mouse_down("left", stop)
                  .on_click(() => updateFleetHarnesses(null, null))
              )
              .when(st.updating, (el) =>
                el.child(svg("mods/workspace-chrome/spinner.svg").size(12).text_color(t.accent).spin(900))
              )
              .child(actionCount > 0 ? `Update All (${actionCount})` : "All Up to Date")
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
      // Upstream latest versions strip
      .when(latestEntries.length > 0, (el) =>
        el.child(
          h_flex()
            .px(14)
            .py(7)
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
      // Error banner if any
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
            .border_color(t.blocked ?? "#d9649a")
            .text_size(11.5)
            .text_color(t.blocked ?? "#d9649a")
            .child(st.error)
        )
      )
      // Body scroll list
      .child(
        v_flex()
          .id("fleet-scroll")
          .flex_1()
          .min_h(0)
          .p(12)
          .gap(8)
          .overflow_y_scrollbar()
          .track_scroll(this.scroll)
          .children(reachableList.map((tr) => this.renderTargetCard(t, tr, busy)))
          .when(unreachableList.length > 0, (el) =>
            el.child(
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
      );
  }

  render() {
    if (props()?.dock || props()?.bar) {
      return this.renderDock();
    }
    return this.renderWindow();
  }
}
