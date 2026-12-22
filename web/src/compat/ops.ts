// Connection string operations shared by the settings section, the cards'
// menus and the palette. On, public, addresses and FIFO are staged like every
// setting; whatever exposes more or cuts clients off asks first. Keys act at once.
import { createElement } from "react";
import { runAction } from "@/actions/registry";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { ID, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { resourceOf } from "@/canvas/ops";
import type { CompatKeyView, CompatRotation, CompatSecret, CompatView } from "@/gen/api/types.gen";
import { copyText } from "@/panel/CopyButton";
import { errorText, refreshEnv, stage } from "@/panel/ops";
import { connectTo } from "@/templates/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { compatApi, compatKey, refreshCompat } from "./api";
import { chooseVariables, configOf, connectionString, isCompatKind, sqsName, type CompatConfig, type CompatKind } from "./logic";
import { ExplicitNote } from "./Snippet";

const fail = (title: string, e: unknown) => toast({ title, description: errorText(e), tone: "danger" });
const viewOf = (id: ID) => queryClient.getQueryData<CompatView>(compatKey.view(id));

/** Whether a store's or queue's connection string is on, the draft included. */
export const compatOn = (r: Resource | undefined) => isCompatKind(r?.kind) && configOf(r?.config).enabled;

/** Stages a change to config.compat. Resolves whether it still waits for a deploy; null when it was refused (the toast says why). */
async function setCompat(envId: ID, r: Resource, change: Partial<CompatConfig>, what: string): Promise<{ staged: boolean } | null> {
  const { fifo, ...cur } = configOf(r.config);
  const compat = { ...cur, ...(r.kind === "queue" ? { fifo } : {}), ...change };
  const cs = await stage(envId, r.id, { config: { ...r.config, compat } }, what);
  // Turning it off takes the variables that read it from other services, in the same draft.
  await Promise.all([refreshEnv(envId), queryClient.invalidateQueries({ queryKey: ["variables"] }), refreshCompat(r.id)]);
  return cs && { staged: cs.changes.some((c) => c.resourceId === r.id && (c.op === "create" || c.path.startsWith("config.compat"))) };
}

/** Turns it on and says what to do next. */
export async function turnOn(envId: ID, id: ID) {
  const r = resourceOf(envId, id);
  if (!r) return;
  const done = await setCompat(envId, r, { enabled: true }, "connection string");
  if (!done) return;
  const next = `onnect a service from its menu, or copy ${r.kind === "kv" ? "REDIS_URL" : "SQS_QUEUE_URL and its key pair"} for a client elsewhere.`;
  toast({
    title: `Connection string of ${r.name} ${done.staged ? "staged" : "is on"}`,
    description: done.staged ? `Deploy to turn it on. Then c${next}` : `C${next}`,
    tone: "success",
    action: done.staged ? { label: "Review", onClick: () => void runAction("canvas.review") } : undefined,
  });
}

/** Turns it off, outside access with it (turning it on again must not reopen that unseen). Asks first when clients may be connected. */
export async function turnOff(envId: ID, id: ID) {
  const r = resourceOf(envId, id);
  if (!r) return;
  if (viewOf(id)?.enabled) {
    const ok = await confirm({
      title: `Turn off the connection string of ${r.name}?`,
      body: `${r.kind === "kv" ? "Redis" : "SQS"} clients are cut off when the change is applied, and the variables of services that read the string are staged for removal with it. Its keys are kept, so turning it on again brings the same string back.`,
      confirmLabel: "Turn off",
      danger: true,
    });
    if (!ok) return;
  }
  await setCompat(envId, r, { enabled: false, public: false }, "connection string");
}

/** Opens it to the internet (asks first) or closes that again. */
export async function setPublic(envId: ID, id: ID, on: boolean) {
  const r = resourceOf(envId, id);
  if (!r) return;
  const limits = configOf(r.config).addresses;
  if (
    on &&
    !(await confirm({
      title: `Open ${r.name} to the internet?`,
      body: `${limits.length ? `Clients at ${limits.join(", ")}` : "Anyone"} holding one of its keys can then ${r.kind === "kv" ? "read its data, and write it with a key that may" : "send and receive its messages"}. Traffic is always encrypted (TLS). ${limits.length ? "" : "You can limit the addresses right below."}`,
      confirmLabel: "Open",
      danger: true,
    }))
  )
    return;
  await setCompat(envId, r, { public: on }, on ? "outside access" : "private access");
}

/** Replaces the allowed addresses. An empty list lets every address in, so removing the last one asks first. */
export async function setAddresses(envId: ID, id: ID, addresses: string[]): Promise<boolean> {
  const r = resourceOf(envId, id);
  if (!r) return false;
  if (
    !addresses.length &&
    !(await confirm({
      title: "Allow every address?",
      body: `This is the last one in the list. Without a list, any address holding a key of ${r.name} gets in. To close it to the outside instead, turn Reachable from outside off.`,
      confirmLabel: "Allow every address",
      danger: true,
    }))
  )
    return false;
  return !!(await setCompat(envId, r, { addresses }, "allowed addresses"));
}

export async function setFifo(envId: ID, id: ID, fifo: boolean) {
  const r = resourceOf(envId, id);
  if (r) await setCompat(envId, r, { fifo }, "FIFO setting");
}

/** Copies the string with its key, read inside the click; without `key` the primary one. Never shown in the toast. */
export async function copyString(envId: ID, id: ID, key?: CompatKeyView, outside = false) {
  const r = resourceOf(envId, id);
  if (!r || !isCompatKind(r.kind)) return;
  const kind: CompatKind = r.kind;
  if (!(await copyText(() => compatApi.reveal(id, key?.id).then((s) => connectionString(kind, s.values, outside)), "the connection string"))) return;
  toast({
    title: `Copied the connection string of ${r.name}`,
    description: [
      kind === "queue" && "As .env lines: the queue's URL, endpoint, region and key pair.",
      key?.permission === "read" ? `It can only read (${key.name}).` : key && `It uses the key ${key.name}.`,
      "Keep it secret.",
    ].filter(Boolean).join(" "),
    tone: "success",
    duration: 3000,
  });
}

/** Resolves the new key, or why there is none, for the dialog's field. */
export async function createKey(id: ID, name: string, permission: "read" | "readwrite"): Promise<CompatSecret | string> {
  try {
    const s = await compatApi.createKey(id, { name, permission });
    void refreshCompat(id);
    return s;
  } catch (e) {
    return errorText(e);
  }
}

/** A new primary key; the old one works until it is revoked. */
export async function rotateKey(id: ID, name: string, redeploy: boolean): Promise<CompatRotation | null> {
  try {
    return await compatApi.rotate(id, redeploy);
  } catch (e) {
    fail(`Rotating the key of ${name} didn't finish`, e);
    return null;
  } finally {
    void refreshCompat(id); // also after a failure: the key may be there while a redeploy failed
  }
}

/** Ends a key at once; the dialog has asked. */
export async function revokeKey(id: ID, k: CompatKeyView, redeploy: boolean): Promise<boolean> {
  try {
    const out = await compatApi.revoke(id, k.id, redeploy);
    const waiting = out.connected.filter((c) => !out.redeployed.includes(c));
    toast({
      title: `Revoked ${k.name}`,
      description: [
        k.primary && `${out.key.name} is the primary key now.`,
        out.redeployed.length > 0 && `Redeploying with it: ${out.redeployed.join(", ")}.`,
        waiting.length > 0 && `Refused until you redeploy them: ${waiting.join(", ")}.`,
      ].filter(Boolean).join(" ") || "Its connections are closed.",
      tone: waiting.length ? "info" : "success",
    });
    return true;
  } catch (e) {
    fail(`Revoking ${k.name} didn't finish`, e);
    return false;
  } finally {
    void refreshCompat(id);
  }
}

/**
 * Stages a connection string's variables on a service as references (D42: the reference draws the wire), under names
 * that replace nothing the service has. When its AWS_ names are taken, it says so first and shows the code that passes the pair.
 */
export async function connectCompat(envId: ID, id: ID, serviceId: ID): Promise<boolean> {
  const r = resourceOf(envId, id);
  const svc = resourceOf(envId, serviceId);
  if (!r || !svc || !isCompatKind(r.kind)) return false;
  let vars;
  try {
    vars = await queryClient.fetchQuery({ queryKey: qk.variables(serviceId), queryFn: () => api.variables(serviceId), staleTime: 0 });
  } catch (e) {
    fail(`Couldn't read the variables of ${svc.name}`, e);
    return false;
  }
  const c = chooseVariables(r.kind, r, Object.fromEntries(vars.map((v) => [v.name, v.value])));
  if (c.already) {
    toast({ title: `${svc.name} already reads the connection string of ${r.name}`, description: "Its Variables tab has the reference. Delete the variable to disconnect it.", tone: "info" });
    return false;
  }
  if (
    c.explicit &&
    !(await confirm({
      title: `${svc.name} already has AWS keys`,
      body: createElement(ExplicitNote, { service: svc.name, names: c.names, fifo: configOf(r.config).fifo, queue: sqsName(viewOf(id)?.variables.find((v) => v.name === "SQS_QUEUE_URL")?.value) ?? r.name }),
      confirmLabel: `Add ${c.names.keyId.replace(/_ACCESS_KEY_ID.*/, "")} variables`,
    }))
  )
    return false;
  return connectTo(envId, id, serviceId, c.variables);
}
