import { afterEach, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { confirm } from "./confirm";
import { confirmDeletes, CUTS, DELETES } from "./confirm-deletes";

vi.mock("./confirm", () => ({ confirm: vi.fn() }));
afterEach(() => vi.clearAllMocks());

const refuses = (title = DELETES) => vi.fn((yes: boolean) => (yes ? Promise.resolve("saved") : Promise.reject(new ApiError(428, title, 'This deletes 2 backups of db. That can\'t be undone. Repeat the request with "confirm": true to confirm.', "confirmation_required"))));

it("says what is deleted, and saves only after a yes", async () => {
  vi.mocked(confirm).mockResolvedValueOnce(true);
  expect(await confirmDeletes(refuses())).toBe("saved");
  expect(vi.mocked(confirm).mock.calls[0]![0].body).toBe("This deletes 2 backups of db. That can't be undone.");

  vi.mocked(confirm).mockResolvedValueOnce(false);
  const send = refuses();
  expect(await confirmDeletes(send)).toBeNull();
  expect(send).toHaveBeenCalledTimes(1);
});

it("asks about nodes that are cut off in their own words", async () => {
  vi.mocked(confirm).mockResolvedValueOnce(true);
  expect(await confirmDeletes(refuses(CUTS))).toBe("saved");
  expect(vi.mocked(confirm).mock.calls[0]![0]).toMatchObject({ title: "Cut nodes off?", confirmLabel: "Save and cut off", danger: true });
});

it("asks with words of its own where they are given", async () => {
  vi.mocked(confirm).mockResolvedValueOnce(true);
  await confirmDeletes(refuses(), { about: "Nightly.", title: "Stop keeping it?", confirmLabel: "Stop" });
  expect(vi.mocked(confirm).mock.calls[0]![0]).toMatchObject({ title: "Stop keeping it?", confirmLabel: "Stop", body: "Nightly. This deletes 2 backups of db. That can't be undone." });
});

it("leaves other refusals to the caller", async () => {
  await expect(confirmDeletes(refuses("Confirmation required"))).rejects.toMatchObject({ status: 428 });
  expect(confirm).not.toHaveBeenCalled();
});
