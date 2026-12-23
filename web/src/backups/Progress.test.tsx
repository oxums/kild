import { QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { setBackupsApi, type BackupsApi } from "./api";
import { Progress } from "./RestoreWizard";
import type { Restore } from "./types";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const restore: Restore = {
  id: "rst_1",
  purpose: "restore",
  backupId: "b1",
  sourceEnvironmentId: "e1",
  sourceResourceId: "pg",
  targetEnvironmentId: "e1",
  targetResourceId: "pg",
  targetResourceName: "Postgres",
  state: "ready",
  steps: [{ name: "cleanup", state: "done", startedAt: null, finishedAt: null, message: "" }],
  stagedVolumeId: "v",
  preRestoreBackupId: "b0",
  changesetId: "",
  error: null,
  resumable: false,
  createdAt: "2026-12-13T10:00:00Z",
  updatedAt: "2026-12-13T10:00:00Z",
};

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setBackupsApi(null);
});

const type = (input: HTMLInputElement, value: string) => {
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
  input.dispatchEvent(new Event("input", { bubbles: true }));
};
const swapButton = () => [...el.querySelectorAll("button")].find((b) => b.textContent?.includes("Swap in"))!;

describe("Swap in", () => {
  it("stays disabled until the target's name is typed exactly, then stages the change", async () => {
    const swapRestore = vi.fn(async (_id: string, _confirm: string) => ({ restore: { ...restore, state: "swapped" as const }, changesetId: "cs_1" }));
    setBackupsApi({ swapRestore } as unknown as BackupsApi);
    await act(async () => root.render(<QueryClientProvider client={queryClient}><Progress restore={restore} onClose={() => {}} /></QueryClientProvider>));

    const input = el.querySelector<HTMLInputElement>("#bk-swap")!;
    expect(swapButton().disabled).toBe(true);
    await act(async () => type(input, "postgres"));
    expect(swapButton().disabled).toBe(true);
    expect(input.getAttribute("aria-invalid")).toBe("true");
    await act(async () => type(input, "Postgres"));
    expect(swapButton().disabled).toBe(false);

    await act(async () => swapButton().click());
    expect(swapRestore).toHaveBeenCalledWith("rst_1", "Postgres");
    expect(el.textContent).toContain("Staged in the changeset bar");
  });

  it("says before and after that a high-availability group is live at once", async () => {
    const swapRestore = vi.fn(async () => ({ restore: { ...restore, state: "swapped" as const }, changesetId: "" }));
    setBackupsApi({ swapRestore } as unknown as BackupsApi);
    queryClient.setQueryData(envQuery("e1").queryKey, { resources: [{ id: "pg", ha: { of: "pg", part: "database" } }] } as unknown as EnvironmentView);
    await act(async () => root.render(<QueryClientProvider client={queryClient}><Progress restore={restore} onClose={() => {}} /></QueryClientProvider>));
    expect(el.textContent).toContain("This is live at once.");
    expect(el.textContent).not.toContain("stages a change");
    await act(async () => type(el.querySelector<HTMLInputElement>("#bk-swap")!, "Postgres"));
    await act(async () => swapButton().click());
    expect(el.textContent).toContain("restarts from the restored copy now");
    expect(el.textContent).not.toContain("changeset bar");
    queryClient.removeQueries({ queryKey: envQuery("e1").queryKey });
  });
});
