import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it } from "vitest";
import type { Check } from "./doctor-logic";
import { CheckChip } from "./doctor-parts";

it("opens a list of parts at its start, and any other check on its first control", async () => {
  const at = document.body.appendChild(document.createElement("div"));
  const root = createRoot(at);
  const focused = async (check: Partial<Check>) => {
    await act(async () => root.render(<CheckChip key={check.id} check={{ title: "Check", status: "warn", command: "true", ...check } as Check} />));
    await act(async () => at.querySelector("button")!.click());
    await act(async () => new Promise((r) => setTimeout(r, 50))); // it moves in the next frame
    return document.activeElement!;
  };
  expect((await focused({ id: "machine.parts", parts: [{ title: "Static sites", works: true }] })).getAttribute("role")).toBe("dialog");
  expect((await focused({ id: "machine.disk" })).getAttribute("aria-label")).toBe("Copy the command");
  await act(async () => root.unmount());
});
