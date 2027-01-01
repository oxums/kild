// What a provider card (its buttons and its context menu) can do. Management
// goes through the components API, so the Components page and Settings → AI
// stay one source of truth; every change refreshes both.
import type { QueryClient } from "@tanstack/react-query";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentInstance } from "@/api/types";
import { errorText } from "@/panel/ops";
import { setComponentEnabled } from "@/screens/component-state";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { parseScope, targetOf } from "../links";
import { settingDef } from "../store";
import { writeSetting } from "../screen-write";
import { aiApi, aiKeys, type AIProvider } from "./api";
import { PREFIX, putProvider, type Use } from "./hooks";
import { deletedWhat } from "./logic";

export const refreshAi = (qc: QueryClient) => Promise.all([qc.invalidateQueries({ queryKey: aiKeys.all }), qc.invalidateQueries({ queryKey: qk.components })]);

async function instanceOf(qc: QueryClient, p: AIProvider): Promise<ComponentInstance | undefined> {
  const list = await qc.fetchQuery({ queryKey: qk.components, queryFn: () => api.components(), staleTime: 5_000 });
  return list.find((c) => c.id === p.id);
}

/** Turns it on or off with the components flow (asks first, hands the default over, offers Undo). */
export async function setProviderEnabled(qc: QueryClient, p: AIProvider, enabled: boolean) {
  try {
    const c = await instanceOf(qc, p);
    if (!c) throw new Error(`${p.name} isn't in the components list any more. Reload the page.`);
    await setComponentEnabled(qc, c, enabled);
  } catch (e) {
    toast({ title: enabled ? `Couldn't turn ${p.name} on` : `Couldn't turn ${p.name} off`, description: errorText(e), tone: "danger" });
  }
  await refreshAi(qc);
}

export async function setDefaultProvider(qc: QueryClient, p: AIProvider) {
  try {
    await api.setDefaultComponent(p.id);
    toast({ title: `${p.name} is the default provider`, description: "The assistant and coding tasks ask it wherever no provider is picked.", tone: "success" });
  } catch (e) {
    toast({ title: `Couldn't make ${p.name} the default`, description: errorText(e), tone: "danger" });
  }
  await refreshAi(qc);
}

/** Writes the use's provider setting (ai.instance…) at the scope Settings is editing. */
export async function pickProviderHere(qc: QueryClient, p: AIProvider, scope: string | undefined, use: Exclude<Use, "access"> = "assistant") {
  const key = `${PREFIX[use]}instance`;
  const def = settingDef(key);
  if (!def) {
    toast({ title: "The AI settings haven't loaded yet", description: "Wait a moment and try again, or reload the page.", tone: "danger" });
    return;
  }
  const at = targetOf(def, parseScope(scope));
  if (await writeSetting(key, p.id, undefined, at))
    toast({ title: `${{ assistant: "The assistant now uses", coding: "Coding tasks now use", query: "The query writer now uses" }[use]} ${p.name}`, description: at.scope === "instance" ? "For everyone on this instance." : `For this ${at.scope}.`, tone: "success" });
  await qc.invalidateQueries({ queryKey: [...aiKeys.all, "providers"] });
}

export async function deleteProvider(qc: QueryClient, p: AIProvider) {
  const ok = await confirm({
    title: `Delete ${p.name}?`,
    body: `${deletedWhat(p.ownKeyCount)} Settings that pick it (ai.instance, ai.coding.instance, assistant.query.instance, coding.access.instance) fall back to the default provider${p.isDefault ? "; as it is the default now, pick another default afterwards" : ""}.`,
    confirmLabel: "Delete",
    danger: true,
    typeToConfirm: p.name,
  });
  if (!ok) return;
  try {
    await api.deleteComponent(p.id, p.name);
    toast({ title: `${p.name} deleted`, tone: "success" });
  } catch (e) {
    toast({ title: `Couldn't delete ${p.name}`, description: errorText(e), tone: "danger" });
  }
  await refreshAi(qc);
}

export async function removeOwnKey(qc: QueryClient, p: AIProvider) {
  const ok = await confirm({
    title: `Remove your key for ${p.name}?`,
    body: "Your requests use the provider's shared key again (if it has one).",
    confirmLabel: "Remove key",
    danger: true,
  });
  if (!ok) return;
  try {
    await aiApi.removeKey(p.id);
    putProvider(qc, { ...p, ownKey: false });
    toast({ title: "Your key is removed", tone: "success" });
  } catch (e) {
    toast({ title: "Couldn't remove your key", description: errorText(e), tone: "danger" });
  }
  await qc.invalidateQueries({ queryKey: aiKeys.health(p.id) });
}
