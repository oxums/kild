// Context menus of the layer screens. Every entry is also a button somewhere.
import { ClipboardCopy, Eraser, Fingerprint, Focus, Hammer, History, Layers, ListTree, Maximize2, Pin, PinOff, RefreshCcw, Scissors, SlidersHorizontal, Trash2 } from "lucide-react";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { hoursText, IMAGES, lastBuild } from "./logic";
import * as ops from "./ops";
import { imageMenu } from "../menus";
import { clearServiceCache } from "../service";
import type { Layer, LayerService, Shown, ShownGroup, StepRow, StepsView } from "./types";

/** Why nothing can be changed about the layers of an outside BuildKit. */
export const NOT_OURS = "This BuildKit is not Kild's (buildkitAddress). Its own rules decide";

const NO_DEPLOY = "You need the Deploy right on every project that uses it";
const NO_KEEP = "You need the Manage right on its project";

/** Why this layer cannot be pinned or unpinned, or false. */
export function noPin(l: Layer, readOnly: boolean): string | false {
  if (readOnly) return NOT_OURS;
  // The server says mayKeep for the pin's project then.
  if (l.pinned) return !l.pin?.serviceId ? "Its pin is among the server's rules or in a project you can't see. Take it away there" : l.mayKeep ? false : NO_KEEP;
  return noKeep(l, readOnly) || (l.never ? "A rule keeps it for good already" : false);
}
const noKeep = (l: Layer, readOnly: boolean) => (readOnly ? NOT_OURS : !l.users[0]?.serviceId ? "Kild does not know which service made it" : l.mayKeep ? false : NO_KEEP);

const sep: MenuEntry = { kind: "separator" };

/** How the page's menus move around it. */
export interface Go {
  project(id: string): void;
  service(projectId: string, serviceId: string): void;
  /** The map, with this layer chosen. */
  layer(l: Layer): void;
  tab(tab: "cleanup" | "rules" | "images", project?: string): void;
  list(project?: string): void;
  /** Nothing of Kild's decides about these layers. */
  readOnly: boolean;
}

export function layerMenu(l: Shown, go: Go, times: number[], onMap = false): MenuEntry[] {
  if (l.image) return imageMenu(l.image);
  const u = l.users[0];
  const b = lastBuild(l);
  const noTime = noKeep(l, go.readOnly);
  const keep = (h: number): MenuEntry => ({ kind: "item", label: hoursText(h), onSelect: () => void ops.keepStep({ projectId: u!.projectId, serviceId: u!.serviceId, step: l.step, keep: "hours", hours: h }, l.label) });
  return [
    ...(onMap ? [] : [{ kind: "item", label: "Show on the map", icon: Focus, onSelect: () => go.layer(l) } satisfies MenuEntry]),
    { kind: "item", label: l.pinned ? "Unpin" : "Pin", icon: l.pinned ? PinOff : Pin, disabled: noPin(l, go.readOnly), onSelect: () => void ops.pinLayer(l) },
    { kind: "submenu", label: "Keep for", icon: History, disabled: noTime, items: [...times.map(keep), sep, { kind: "item", label: "By the rules", onSelect: () => void ops.keepStep({ projectId: u!.projectId, serviceId: u!.serviceId, step: l.step, keep: "default" }, l.label) }] },
    { kind: "item", label: "Open last build", icon: Hammer, disabled: b ? false : "Not known", onSelect: () => ops.openBuild(b!.projectId, b!.environmentId, b!.serviceId, b!.deploymentId!) },
    { kind: "item", label: "Steps of this service", icon: Layers, disabled: u?.serviceId ? false : "Kild does not know which service made it", onSelect: () => go.service(u!.projectId, u!.serviceId) },
    sep,
    { kind: "item", label: "Copy command", icon: ClipboardCopy, onSelect: () => void ops.copy(l.command, "command") },
    { kind: "item", label: "Copy id", icon: Fingerprint, onSelect: () => void ops.copy(l.id, "layer id") },
    sep,
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: go.readOnly ? NOT_OURS : l.busy ? "A build uses it right now" : l.never ? "It is pinned, or a rule keeps it" : l.mayDelete ? false : NO_DEPLOY, onSelect: () => void ops.deleteLayer(l) },
  ];
}

const real = (id: string) => id !== "shared" && id !== "other";

/** A project on the map, or a service when only one project is shown. */
export function groupMenu(g: ShownGroup, project: string, go: Go): MenuEntry[] {
  if (g.id === IMAGES)
    return [
      { kind: "item", label: "List them", icon: ListTree, onSelect: () => go.tab("images") },
      { kind: "item", label: "Set a limit", icon: SlidersHorizontal, onSelect: () => go.tab("rules") },
    ];
  const own = real(g.id);
  const no = own ? false : "These layers are not one project's";
  return [
    project
      ? { kind: "item", label: "Steps of this service", icon: Layers, disabled: no, onSelect: () => go.service(project, g.id) }
      : { kind: "item", label: "Only this project", icon: Focus, disabled: no, onSelect: () => go.project(g.id) },
    { kind: "item", label: "List its layers", icon: ListTree, disabled: g.id === "other" ? "You can't see these projects" : no, onSelect: () => go.list(project || g.id) },
    ...(project ? [] : [{ kind: "item", label: "Its rules", icon: SlidersHorizontal, disabled: no, onSelect: () => go.tab("rules", g.id) } satisfies MenuEntry]),
    { kind: "item", label: "Copy id", icon: Fingerprint, disabled: no, onSelect: () => void ops.copy(g.id, project ? "service id" : "project id") },
    sep,
    project
      ? { kind: "item", label: "Clear build cache…", icon: Eraser, danger: true, disabled: no || (g.mayDelete ? false : NO_DEPLOY), onSelect: () => void clearServiceCache(g.id, g.name) }
      : { kind: "item", label: "Delete its layers…", icon: Trash2, danger: true, disabled: go.readOnly ? NOT_OURS : no || (g.mayDelete ? false : NO_DEPLOY), onSelect: () => void ops.cleanUp({ unusedHours: 0, projectId: g.id }, `Delete the layers of ${g.name}?`) },
  ];
}

export function mapMenu(project: string, go: Go): MenuEntry[] {
  return [
    { kind: "item", label: "Clean up…", icon: Scissors, onSelect: () => go.tab("cleanup") },
    { kind: "item", label: "Rules", icon: SlidersHorizontal, onSelect: () => go.tab("rules") },
    { kind: "item", label: "List all layers", icon: ListTree, onSelect: () => go.list() },
    ...(project ? [{ kind: "item", label: "All projects", icon: Maximize2, onSelect: () => go.project("") } satisfies MenuEntry] : []),
    sep,
    { kind: "item", label: "Read again", icon: RefreshCcw, onSelect: () => void ops.refreshLayers() },
  ];
}

export function stepMenu(v: StepsView, r: StepRow, times: number[], readOnly: boolean): MenuEntry[] {
  const no = readOnly ? NOT_OURS : v.mayKeep ? false : NO_KEEP;
  const set = (keep: "always" | "hours" | "default", hours?: number) => () => void ops.keepStep({ projectId: v.projectId, serviceId: v.serviceId, step: r.step, keep, hours }, r.label);
  return [
    { kind: "item", label: r.keep === "always" ? "Unpin" : "Pin", icon: r.keep === "always" ? PinOff : Pin, disabled: no, onSelect: set(r.keep === "always" ? "default" : "always") },
    { kind: "submenu", label: "Keep for", icon: History, disabled: no, items: [...times.map((h): MenuEntry => ({ kind: "item", label: hoursText(h), checked: r.keep === "hours" && r.hours === h, onSelect: set("hours", h) })), sep, { kind: "item", label: "By the rules", checked: r.keep === "default", onSelect: set("default") }] },
    { kind: "item", label: "Copy command", icon: ClipboardCopy, onSelect: () => void ops.copy(r.command, "command") },
    sep,
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: readOnly ? NOT_OURS : r.layer ? (r.keep === "always" ? "It is pinned" : v.mayDelete ? false : NO_DEPLOY) : "Its layer is not there", onSelect: () => void ops.cleanUp({ layers: [r.layer!] }, `Delete ${r.label}?`) },
  ];
}

export function serviceLayersMenu(s: Pick<LayerService, "projectId" | "serviceId" | "service" | "mayDelete">, go: Go): MenuEntry[] {
  return [
    { kind: "item", label: "Show on the map", icon: Focus, onSelect: () => go.project(s.projectId) },
    { kind: "item", label: "Rules of its project", icon: SlidersHorizontal, onSelect: () => go.tab("rules", s.projectId) },
    mentionItem(resourceMention("", s.serviceId, s.service)),
    { kind: "item", label: "Copy id", icon: Fingerprint, onSelect: () => void ops.copy(s.serviceId, "service id") },
    sep,
    { kind: "item", label: "Clear build cache…", icon: Eraser, danger: true, disabled: s.mayDelete ? false : NO_DEPLOY, onSelect: () => void clearServiceCache(s.serviceId, s.service) },
  ];
}
