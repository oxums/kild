// Context menus of the tokens screen: the fastest way to every row action.
// Each entry is also a visible button or reachable from the "…" button.
import { Copy, FlaskConical, Hash, Pencil, Power, PowerOff, RefreshCw, Trash2, FileCode2, Ban } from "lucide-react";
import type { MenuEntry } from "@/ui/menu-types";
import { copy } from "@/panel/ops";
import { tokenState } from "./logic";
import type { Token, Trust } from "./types";

export interface TokenHandlers {
  rotate(): void;
  revoke(): void;
}

export function tokenMenu(t: Token, h: TokenHandlers): MenuEntry[] {
  const state = tokenState(t);
  const inactive = state === "revoked" ? "Already revoked" : state === "expired" ? "Already expired" : false;
  return [
    { kind: "item", label: "Copy id", icon: Hash, onSelect: () => void copy(t.id, "id") },
    { kind: "item", label: "Copy hint", icon: Copy, onSelect: () => void copy(t.hint, "hint") },
    { kind: "separator" },
    {
      kind: "item",
      label: "Rotate…",
      icon: RefreshCw,
      disabled: inactive || (t.type === "fed" ? "Federated tokens are short-lived; CI gets a new one every run" : t.type === "oauth" ? "Apps refresh their own tokens" : false),
      onSelect: h.rotate,
    },
    { kind: "item", label: "Revoke…", icon: Ban, danger: true, disabled: state === "revoked" ? "Already revoked" : false, onSelect: h.revoke },
  ];
}

export interface CliHandlers {
  rename(): void;
  revoke(): void;
}

/** A linked CLI (a token from `kild link`): rename, copy its id, revoke. */
export function cliMenu(t: Token, h: CliHandlers): MenuEntry[] {
  return [
    { kind: "item", label: "Rename", icon: Pencil, onSelect: h.rename },
    { kind: "item", label: "Copy token id", icon: Hash, onSelect: () => void copy(t.id, "token id") },
    ...(t.device?.ip ? [{ kind: "item" as const, label: "Copy address", icon: Copy, onSelect: () => void copy(t.device!.ip, "address") }] : []),
    { kind: "separator" },
    { kind: "item", label: "Revoke…", icon: Ban, danger: true, disabled: t.revokedAt ? "Already revoked" : false, onSelect: h.revoke },
  ];
}

export interface TrustHandlers {
  copyWorkflow(): void;
  test(): void;
  edit(): void;
  toggle(): void;
  remove(): void;
}

export function trustMenu(t: Trust, h: TrustHandlers): MenuEntry[] {
  return [
    { kind: "item", label: "Copy id", icon: Hash, onSelect: () => void copy(t.id, "trust rule id") },
    { kind: "item", label: "Copy workflow snippet", icon: FileCode2, onSelect: h.copyWorkflow },
    { kind: "separator" },
    { kind: "item", label: "Test…", icon: FlaskConical, onSelect: h.test },
    { kind: "item", label: "Edit…", icon: Pencil, onSelect: h.edit },
    { kind: "item", label: t.disabled ? "Turn on" : "Turn off", icon: t.disabled ? Power : PowerOff, onSelect: h.toggle },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: h.remove },
  ];
}
