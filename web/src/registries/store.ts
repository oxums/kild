// Which registry login is being added or changed (./LoginSheet). Outside React
// so a failed deployment, an image field, a link and the menus open it from
// anywhere; ./RegistriesHost draws it.
import { useSyncExternalStore } from "react";
import type { At, RegistryLoginView } from "./api";

export interface AskLogin extends At {
  /** The registry it is for, or the image that wants it (then the check reads that one). */
  host?: string;
  image?: string;
  /** Change this one instead of adding one. */
  edit?: RegistryLoginView;
  /** Offered once the login is saved. */
  deploy?: { resourceId: string; name: string };
}

let seq = 0;
let ui: { ask: AskLogin; seq: number; open: boolean } | null = null;
const subs = new Set<() => void>();
const emit = () => subs.forEach((f) => f());

export function openLogin(ask: AskLogin) {
  ui = { ask, seq: ++seq, open: true };
  emit();
}
/** What was shown stays while the sheet slides out. shown: a sheet closes itself and not the one opened after it. */
export function closeLogin(shown: number) {
  if (ui?.seq === shown) ui = { ...ui, open: false };
  emit();
}
export const useLoginUi = () =>
  useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => void subs.delete(f);
    },
    () => ui,
  );
