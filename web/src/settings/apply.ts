// Writes appearance settings onto :root as CSS variables, and keeps derived
// non-React consumers (metrics window size) in step.
import { metricsStore } from "@/live/stores";
import { getSetting, settingSource, subscribeAll } from "./store";

const colorVars: [string, Parameters<typeof getSetting>[0]][] = [
  ["--k-net-in", "ui.color.net_in"],
  ["--k-net-out", "ui.color.net_out"],
  ["--k-ram", "ui.color.ram"],
  ["--k-cpu", "ui.color.cpu"],
  ["--k-disk-read", "ui.color.disk_read"],
  ["--k-disk-write", "ui.color.disk_write"],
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

function apply() {
  const root = document.documentElement;
  // Only colours the user changed: a palette's own colours are the fallbacks
  // (src/styles/palettes.css), and light palettes read the -light copy.
  for (const [v, key] of colorVars) {
    if (settingSource(key) === "default") {
      root.style.removeProperty(v);
      root.style.removeProperty(`${v}-light`);
      continue;
    }
    const c = String(getSetting(key));
    root.style.setProperty(v, c);
    root.style.setProperty(`${v}-light`, `color-mix(in oklab, ${c} var(--k-light-mix, 72%), black)`);
  }
  root.style.setProperty("--k-scale", String(getSetting("ui.layout.scale")));
  root.style.setProperty("--k-radius", String(getSetting("ui.layout.radius")));
  root.style.setProperty("--k-dur", String(1 / getSetting("ui.motion.speed")));
  root.style.setProperty("--k-open-scale", String(getSetting("ui.motion.app_open_scale")));
  root.style.setProperty("--k-status-ring", `${getSetting("ui.canvas.node.status_ring")}px`);
  // Themes (P2b, src/styles/themes.css).
  root.style.setProperty("--k-light-mix", `${Math.round(getSetting("ui.theme.light.color_strength") * 100)}%`);
  root.style.setProperty("--k-hc-focus", String(getSetting("ui.theme.hc.focus_color")));
  root.style.setProperty("--k-hc-focus-w", `${getSetting("ui.theme.hc.focus_width")}px`);
  root.style.setProperty("--k-panel-w", `${getSetting("ui.layout.panel_width")}px`);
  const reduce = getSetting("ui.motion.reduce");
  if (reduce === "system") root.removeAttribute("data-motion");
  else root.setAttribute("data-motion", reduce === "always" ? "reduce" : "full");
  metricsStore.capacity = Math.max(10, Math.round(getSetting("ui.canvas.sparkline_window") / 1000));
}

export function startApplyingSettings() {
  apply();
  return subscribeAll(apply);
}
