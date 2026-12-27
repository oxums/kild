// The mock's master-key recovery and component default hand-over, mirroring
// core/secrets (RecoveryCode, RecoveryFile) and core/api (handOverDefault,
// componentUsage) closely enough for the UI to exercise every branch.
import { ApiError } from "@/api/api";
import type { ComponentInstance, RecoveryKey } from "@/api/types";
import type { MockServer } from "./server";

const B32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";

/** 32 random bytes as core/secrets.RecoveryCode prints them: RFC 4648 base32 without padding, 13 groups of 4. */
export function newRecoveryCode(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(32));
  let bits = 0;
  let acc = 0;
  let out = "";
  for (const b of bytes) {
    acc = ((acc << 8) | b) & 0xfff;
    bits += 8;
    while (bits >= 5) {
      out += B32[(acc >>> (bits - 5)) & 31];
      bits -= 5;
    }
  }
  if (bits > 0) out += B32[(acc << (5 - bits)) & 31];
  return out.match(/.{1,4}/g)!.join("-");
}

export function mockRecoveryKey(code: string, instance = "Kild (demo)"): RecoveryKey {
  // shortcut: the key id comes from the code, not sha256(key) like the server's; fine for a demo.
  const keyId = [...code.replace(/-/g, "").slice(0, 8)].map((ch) => B32.indexOf(ch).toString(16).padStart(2, "0")).join("");
  const at = new Date().toISOString();
  const text = `Kild recovery key
=================

Instance:   ${instance}
Key id:     ${keyId}
Saved at:   ${at}

    ${code}

This key decrypts every secret stored by this Kild instance (variables,
component credentials, secret settings). Kild keeps it in <data>/keys/master.key.
If that file is lost and you do not have this copy, the secrets are gone.

Keep this file somewhere safe and offline (a password manager, a printed copy).
Anyone with it and a copy of the database can read your secrets.

To restore: write the key above into <data>/keys/master.key, or start Kild with
KILD_MASTER_KEY set to it. The dashes are optional.
`;
  return { code, keyId, fileName: `kild-recovery-key-${keyId}.txt`, text, at };
}

/** shortcut: the mock has no explicit bindings, so every resource inherits the default container backend, network, builder and ingress. */
export function componentUsageOf(server: MockServer, c: ComponentInstance) {
  const all = c.isDefault && ["container", "network", "builder", "ingress"].includes(c.kind) ? Object.values(server.state.resources).flat() : [];
  return { count: all.length, resources: all.slice(0, 20).map((r) => ({ id: r.id, name: r.name, environmentId: r.environmentId, inherited: true })) };
}

/** Like core/api handOverDefault: before disabling a kind's default, another instance takes over (and is started). */
export function handOverDefault(server: MockServer, id: string, newDefault?: string): void {
  const list = server.state.components;
  const c = list.find((x) => x.id === id);
  if (!c?.isDefault) return;
  const others = list.filter((x) => x.kind === c.kind && x.id !== id);
  const next = others.find((x) => x.id === newDefault);
  if (next) {
    c.isDefault = false;
    next.isDefault = true;
    if (!next.enabled) server.setEnabled(next.id, true);
    server.persist();
    return;
  }
  if (newDefault) throw new ApiError(422, "Not an instance of this kind", `${newDefault} is not another ${c.kind} instance.`, "bad_new_default");
  if (others.length)
    throw new ApiError(
      409,
      "Pick a new default first",
      `“${c.name}” is the default for its kind. Pass ?newDefault= one of ${others.map((o) => `“${o.name}” (${o.id})`).join(", ")}.`,
      "default_needs_replacement",
    );
  const u = componentUsageOf(server, c);
  if (u.count > 0) {
    const names = u.resources.slice(0, 3).map((r) => `“${r.name}”`);
    const more = u.count > names.length ? ` and ${u.count - names.length} more` : "";
    throw new ApiError(409, "In use", `“${c.name}” is the only ${c.kind} instance and ${names.join(", ")}${more} use it. Add another instance of this kind first.`, "component_in_use");
  }
}
