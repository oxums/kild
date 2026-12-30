import { expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { previewSetting, writeSetting } from "./screen-write";
import { getSetting, hearResolved, holdEdit, loadResolved, putResolved, releaseEdit, resolvedSetting } from "./store";
import type { ResolvedSetting } from "./types";

const KEY = "ui.logs.wrap";
const own = (value: unknown): ResolvedSetting => ({ key: KEY, value, source: "override", ref: { scope: "user" } });

it("an answer to an older change never undoes a newer one", async () => {
  const answers: { ok(): void; no(): void }[] = [];
  setApi({ setSetting: (_: string, v: unknown) => new Promise((res, rej) => answers.push({ ok: () => res(own(v)), no: () => rej(new Error("refused")) })) } as unknown as KildApi);
  putResolved(own("saved"));

  const first = writeSetting(KEY, "one");
  holdEdit(KEY, resolvedSetting(KEY)); // the next change waits for its debounced save
  previewSetting(KEY, "two");
  answers[0]!.ok();
  hearResolved(own("one")); // its live event
  await first;
  expect(getSetting(KEY)).toBe("two");

  const second = writeSetting(KEY, "two");
  releaseEdit(KEY);
  await vi.waitFor(() => expect(answers).toHaveLength(2));
  answers[1]!.no();
  expect(await second).toBe(false);
  expect(getSetting(KEY)).toBe("one"); // back to what the server has

  const a = writeSetting(KEY, "a");
  const b = writeSetting(KEY, "b");
  loadResolved([own("one")]); // everything loaded anew meanwhile
  expect(getSetting(KEY)).toBe("b");
  expect(answers).toHaveLength(3); // b waits for a
  answers[2]!.no();
  await a;
  await vi.waitFor(() => expect(answers).toHaveLength(4));
  answers[3]!.ok();
  await b;
  expect(getSetting(KEY)).toBe("b");
});
