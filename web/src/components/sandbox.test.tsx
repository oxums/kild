import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import { limits, reaches, sandboxOf } from "./sandbox";
import { SandboxChip } from "./SandboxChip";
import { setApi, type KildApi } from "@/api/api";
import { putResolved } from "@/settings/store";

it("knows a sandboxed version by its platform, and what it reaches by its list", () => {
  expect(sandboxOf({ platforms: ["linux/amd64"], permissions: [{ name: "internet" }] })).toBeUndefined();
  const none = sandboxOf({ platforms: ["wasm"], permissions: [{ name: "secrets" }] })!;
  expect(reaches(none)).toBe("Reaches nothing on the network.");
  const some = sandboxOf({ platforms: ["wasm"], permissions: [{ name: "internet", values: ["a.example"] }, { name: "internet", values: ["b.example"] }] })!;
  expect(reaches(some)).toBe("Reaches only a.example and b.example. Nothing else on the network.");
  // One line without hosts is all of them, also next to one with hosts.
  const any = sandboxOf({ platforms: ["wasm"], permissions: [{ name: "internet", values: ["a.example"] }, { name: "internet" }] })!;
  expect(reaches(any)).toContain("any public address");
  expect(limits(any)).toBe("Has a limit for memory and for the time of each call.");
  expect(limits({ ...any, memoryBytes: 128 * 2 ** 20, callTimeoutMs: 30_000 })).toContain("128mb of memory (component.wasm.memory) and 30s");
});

it("says on a click what it cannot do and what it still sees", async () => {
  const settings = vi.fn(async () => ({ defs: [], values: [] }));
  setApi({ settings } as unknown as KildApi);
  const at = document.body.appendChild(document.createElement("div"));
  const root = createRoot(at);
  await act(async () => root.render(<SandboxChip />));
  expect(at.textContent).toBe("");
  await act(async () => root.render(<SandboxChip sandbox={{ internet: false, hosts: [] }} />));
  expect(settings).toHaveBeenCalledWith({ all: true }); // before any click: the label itself depends on it
  await act(async () => at.querySelector("button")!.click());
  expect(document.body.textContent).toContain("including the credentials you enter here");
  expect(document.body.textContent).toContain("Sees no files on this server.");
  expect(document.body.textContent).not.toContain("may be missing");
  // A server that takes what its kernel has: the label says so.
  await act(async () => putResolved({ key: "component.wasm.sandbox", value: "best-effort", source: "override", ref: { scope: "instance" } }));
  expect(at.querySelector("button")!.getAttribute("aria-label")).toMatch(/perhaps not fully/);
  expect(document.body.textContent).toContain("One wall around it may be missing");
  await act(async () => putResolved({ key: "component.wasm.sandbox", value: "strict", source: "default" }));
  await act(async () => root.unmount());
});
