// Changes to HTTP addresses and a row's menu, shared by the buttons and the menus.
import { Copy, Pencil, Power, Terminal, Trash2 } from "lucide-react";
import { queryClient } from "@/app/queryClient";
import type { TcpAddressCreate, TcpAddressView } from "@/gen/api/types.gen";
import { copyText } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { tcpHttpApi, tcpKey } from "./api";
import { plural, revokeText, shortUrl } from "./logic";

/** Writes the cached list; a read already on its way is dropped, since it may be older than this. */
async function edit(envId: string, f: (l: TcpAddressView[]) => TcpAddressView[]) {
  await queryClient.cancelQueries({ queryKey: tcpKey.list(envId) });
  queryClient.setQueryData<TcpAddressView[]>(tcpKey.list(envId), (l) => l && f(l));
}
const refresh = (envId: string) => void queryClient.invalidateQueries({ queryKey: tcpKey.list(envId) });

/** Throws what the server says, for the form to show. */
export async function makeAddress(envId: string, resourceId: string, port: Pick<TcpAddressCreate, "protocol" | "publicPort">, note: string): Promise<TcpAddressView> {
  const a = await tcpHttpApi.create(resourceId, { ...port, note: note.trim() || undefined });
  await edit(envId, (l) => [a, ...l.filter((x) => x.id !== a.id)]);
  refresh(envId);
  return a;
}

/** Shows at once; rolls back and says why when the server refuses. */
async function patch(a: TcpAddressView, body: { disabled?: boolean; note?: string }, what: string): Promise<boolean> {
  const env = a.environmentId;
  const put = (p: Partial<TcpAddressView>) => edit(env, (l) => l.map((x) => (x.id === a.id ? { ...x, ...p } : x)));
  await put(body);
  try {
    await tcpHttpApi.update(a.id, body);
    return true;
  } catch (e) {
    await put(body.note === undefined ? { disabled: a.disabled } : { note: a.note });
    toast({ tone: "danger", title: `Couldn't ${what}`, description: errorText(e) });
    return false;
  } finally {
    refresh(env);
  }
}

export async function switchAddress(a: TcpAddressView, on: boolean) {
  const ok = await patch(a, { disabled: !on }, `switch the address ${on ? "on" : "off"}`);
  if (ok && !on && a.open)
    toast({ title: "Address switched off", description: `${plural(a.open, "open connection")} closed.`, undo: () => switchAddress({ ...a, disabled: true, open: 0 }, true) });
}

export const saveNote = (a: TcpAddressView, note: string) => patch(a, { note: note.trim() }, "save the note");

export async function revokeAddress(a: TcpAddressView) {
  // The list's count can be half a minute old, and this one is what people decide on.
  const now = await tcpHttpApi.get(a.id).catch(() => a);
  if (!(await confirm({ title: a.note ? `Revoke the address for “${a.note}”?` : "Revoke this address?", body: revokeText(now), confirmLabel: "Revoke", danger: true }))) return;
  try {
    await tcpHttpApi.revoke(a.id);
    await edit(a.environmentId, (l) => l.filter((x) => x.id !== a.id));
    toast({ tone: "success", title: "Address revoked", description: shortUrl(a) });
  } catch (e) {
    toast({ tone: "danger", title: "Couldn't revoke the address", description: errorText(e) });
  }
  refresh(a.environmentId);
}

const copyIt = (text: string, what: string) => void copyText(text, what).then((ok) => ok && toast({ tone: "success", title: `Copied the ${what}`, duration: 1800 }));

export function addressMenu(a: TcpAddressView, readOnly: string | false, on: { editNote(): void; revoke(): void }): MenuEntry[] {
  return [
    { kind: "item", label: "Copy address", icon: Copy, onSelect: () => copyIt(a.url, "address") },
    { kind: "item", label: "Copy command", icon: Terminal, onSelect: () => copyIt(a.command, "command") },
    { kind: "item", label: a.disabled ? "Switch on" : "Switch off", icon: Power, disabled: readOnly, onSelect: () => void switchAddress(a, a.disabled) },
    { kind: "item", label: "Edit note", icon: Pencil, disabled: readOnly, onSelect: on.editNote },
    { kind: "separator" },
    { kind: "item", label: "Revoke…", icon: Trash2, danger: true, disabled: readOnly, onSelect: on.revoke },
  ];
}
