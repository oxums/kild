// What a component in WebAssembly may do, in words. The rules are the server's
// (core/component/wasm.go): it alone is held to the permissions it declares.
import { bytes, duration } from "@/lib/format";
import type { ComponentSandbox } from "./api";
import type { IndexVersionView } from "./index/api";

/** What holds a version of the index; undefined for a program, which nothing holds. */
export function sandboxOf(v: Pick<IndexVersionView, "platforms" | "permissions"> | undefined): ComponentSandbox | undefined {
  if (!v?.platforms.includes("wasm")) return undefined;
  const net = v.permissions.filter((p) => p.name === "internet");
  const any = net.some((p) => !p.values?.length); // one line without hosts means all of them
  return { internet: net.length > 0, hosts: any ? [] : net.flatMap((p) => p.values ?? []) };
}

const list = new Intl.ListFormat("en-GB");

export function reaches(s: ComponentSandbox): string {
  if (!s.internet) return "Reaches nothing on the network.";
  if (!s.hosts.length) return "Reaches any public address on the internet.";
  return `Reaches only ${list.format(s.hosts)}. Nothing else on the network.`;
}

/** The limits with their settings, which the popover turns into links. */
export function limits(s: ComponentSandbox): string {
  if (!s.memoryBytes || !s.callTimeoutMs) return "Has a limit for memory and for the time of each call.";
  return `Has ${bytes(s.memoryBytes)} of memory (component.wasm.memory) and ${duration(s.callTimeoutMs)} for each call (component.wasm.call_timeout). Over a limit, Kild stops it and starts it again.`;
}
