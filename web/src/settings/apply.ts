// Writes appearance settings onto :root as CSS variables, and keeps derived
// non-React consumers (metrics window size) in step.
import { metricsStore } from "@/live/stores";
import { getSetting, settingSource, subscribeAll } from "./store";

const colorVars: [string, Parameters<typeof getSetting>[0]][] = [
  ["--k-net-in", "ui.color.net_in"],
  ["--k-net-out", "ui.color.net_out"],
  ["--k-ram", "ui.color.ram"],
  ["--k-swap", "ui.color.swap"],
  ["--k-cpu", "ui.color.cpu"],
  ["--k-gpu", "ui.color.gpu"],
  ["--k-disk-read", "ui.color.disk_read"],
  ["--k-disk-write", "ui.color.disk_write"],
  ["--k-visitors", "ui.color.visitors"],
  ["--k-pageviews", "ui.color.pageviews"],
  ["--k-filtered", "ui.color.filtered"],
  ["--k-live", "ui.color.live"],
  ["--k-building", "ui.color.building"],
  ["--k-crashed", "ui.color.crashed"],
  ["--k-restarting", "ui.color.restarting"],
  ["--k-paused", "ui.color.paused"],
  ["--k-queued", "ui.color.queued"],
  ["--k-old", "ui.color.old"],
  ["--k-selected", "ui.color.selected"],
  ["--k-staged", "ui.color.staged"],
  ["--k-accent", "ui.color.accent"],
];

const last = new Map<string, string | null>();
/** Sets (or, with null, removes) a :root variable only when it changed: every write restyles the whole page. */
function put(root: HTMLElement, name: string, value: string | null) {
  if (last.get(name) === value) return;
  last.set(name, value);
  if (value === null) root.style.removeProperty(name);
  else root.style.setProperty(name, value);
}

function apply() {
  const root = document.documentElement;
  // Only colours the user changed: a palette's own colours are the fallbacks
  // (src/styles/palettes.css), and light palettes read the -light copy.
  for (const [v, key] of colorVars) {
    if (settingSource(key) === "default") {
      put(root, v, null);
      put(root, `${v}-light`, null);
      continue;
    }
    const c = String(getSetting(key));
    put(root, v, c);
    put(root, `${v}-light`, `color-mix(in oklab, ${c} var(--k-light-mix, 72%), black)`);
  }
  put(root, "--k-scale", String(getSetting("ui.layout.scale")));
  put(root, "--k-radius", String(getSetting("ui.layout.radius")));
  put(root, "--k-dur", String(1 / getSetting("ui.motion.speed")));
  put(root, "--k-open-scale", String(getSetting("ui.motion.app_open_scale")));
  put(root, "--k-status-ring", `${getSetting("ui.canvas.node.status_ring")}px`);
  // Themes (P2b, src/styles/themes.css).
  put(root, "--k-light-mix", `${Math.round(getSetting("ui.theme.light.color_strength") * 100)}%`);
  put(root, "--k-hc-focus", String(getSetting("ui.theme.hc.focus_color")));
  put(root, "--k-hc-focus-w", `${getSetting("ui.theme.hc.focus_width")}px`);
  put(root, "--k-panel-w", `${getSetting("ui.layout.panel_width")}px`);
  const reduce = getSetting("ui.motion.reduce");
  const motion = reduce === "system" ? null : reduce === "always" ? "reduce" : "full";
  if (root.getAttribute("data-motion") !== motion) {
    if (motion === null) root.removeAttribute("data-motion");
    else root.setAttribute("data-motion", motion);
  }
  metricsStore.capacity = Math.max(10, Math.round(getSetting("ui.canvas.sparkline_window") / 1000));
}

export function startApplyingSettings() {
  apply();
  return subscribeAll(apply);
}
