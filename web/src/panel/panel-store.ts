// State shared between the service panel, its tabs and the actions registered
// for the palette and context menus (kept outside React so actions can reach it).
import { useEffect, useRef, useSyncExternalStore } from "react";
import { canvasHandle } from "@/canvas/handle";

export interface PanelHandle {
  envId: string;
  resourceId: string;
  setTab(tab: string): void;
  close(): void;
}

type Listener = () => void;
const listeners = new Set<Listener>();
const emit = () => listeners.forEach((f) => f());
const sub = (f: Listener) => {
  listeners.add(f);
  return () => listeners.delete(f);
};

let panel: PanelHandle | null = null;
export type LogTab = "build" | "runtime";
/** The deployment page's tabs; "diff-live" is the diff tab compared with the live deployment. */
export type SheetTab = LogTab | "diff" | "diff-live" | "security" | "maps";
let sheet: { resourceId: string; deploymentId: string; tab?: SheetTab } | null = null;

export function setPanel(h: PanelHandle | null) {
  panel = h;
  emit();
}
export function getPanel() {
  return panel;
}
/** getPanel for rendering: follows the panel opening and closing. */
export function usePanel() {
  return useSyncExternalStore(sub, getPanel);
}

/** How many panels that can show the deployment page are open. It ends with the last of them, or it would stand over the next service. */
let hosts = 0;
export function useSheetHost() {
  const kept = useRef<typeof sheet>(null);
  useEffect(() => {
    hosts++;
    if (kept.current && !sheet) sheet = kept.current; // StrictMode ends a panel that stays, and begins it again
    return () => {
      hosts--;
      kept.current = sheet;
      if (!hosts && sheet) closeDeployment();
    };
  }, []);
}

/** The page lives in the service's panel, so without one that opens first. Away from the canvas nothing can: kept, it would stand over the next service. */
export function openDeployment(resourceId: string, deploymentId: string, tab?: SheetTab) {
  if (!hosts) {
    const canvas = canvasHandle.get();
    if (!canvas) return;
    canvas.openResource(resourceId, "deployments");
  }
  sheet = { resourceId, deploymentId, tab };
  emit();
}
export function closeDeployment() {
  sheet = null;
  emit();
}
export const getDeploymentSheet = () => sheet;
export function useDeploymentSheet() {
  return useSyncExternalStore(sub, getDeploymentSheet);
}

// One-shot requests ("start renaming", "open the icon picker", "add a variable")
// from actions to whichever component is mounted. A counter per name: a
// component reacts when its count changes.
const signals = new Map<string, number>();
export function signal(name: string) {
  signals.set(name, (signals.get(name) ?? 0) + 1);
  emit();
}
// "Change icon" from the canvas: the panel may not be showing that resource
// yet, so the request waits until its header renders it.
let iconFor: string | null = null;
export function requestIconPicker(resourceId: string) {
  if (panel?.resourceId === resourceId) return signal("panel.icon");
  iconFor = resourceId;
}
export const iconRequested = (resourceId: string) => iconFor === resourceId;
export function clearIconRequest(resourceId: string) {
  if (iconFor === resourceId) iconFor = null;
}

// "Show references" on a wire: open the Variables tab filtered to the referencing key.
// Read when the tab mounts (or on the signal if it is already open), cleared after.
let filterFor: { resourceId: string; q: string } | null = null;
export function requestVariableFilter(resourceId: string, q: string) {
  filterFor = { resourceId, q };
  signal("variable.filter");
}
export const variableFilter = (resourceId: string) => (filterFor?.resourceId === resourceId ? filterFor.q : "");
export function clearVariableFilter(resourceId: string) {
  if (filterFor?.resourceId === resourceId) filterFor = null;
}

// A mentioned function file: the Code tab opens it. Read when the tab mounts, or on the signal if it is open.
let fileFor: { resourceId: string; path: string } | null = null;
export function requestFunctionFile(resourceId: string, path: string) {
  fileFor = { resourceId, path };
  signal("function.file");
}
/** The file asked for, once. */
export function takeFunctionFile(resourceId: string): string | undefined {
  if (fileFor?.resourceId !== resourceId) return undefined;
  const { path } = fileFor;
  fileFor = null;
  return path;
}

// "Superuser setup…": the Deployments tab's card scrolls into view and flashes.
// Read when the card mounts (or on the signal if it is already showing), cleared after.
let superuserFor: string | null = null;
export function requestSuperuser(resourceId: string) {
  superuserFor = resourceId;
  signal("panel.superuser");
}
export const superuserRequested = (resourceId: string) => superuserFor === resourceId;
export function clearSuperuserRequest(resourceId: string) {
  if (superuserFor === resourceId) superuserFor = null;
}

export function useSignal(name: string): number {
  return useSyncExternalStore(sub, () => signals.get(name) ?? 0);
}

/** Runs fn after mount each time `name` is signalled (never for signals sent before mounting). */
export function useOnSignal(name: string, fn: () => void) {
  const n = useSignal(name);
  const seen = useRef(n);
  useEffect(() => {
    if (n === seen.current) return;
    seen.current = n;
    fn();
  });
}
