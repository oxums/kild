// A refresh that fails keeps what is on the page and says so once, unless the right to see it or the thing itself is gone.
import { InfiniteQueryObserver, QueryObserver, type QueryKey } from "@tanstack/react-query";
import { afterEach, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { oldData } from "./old-data";
import { queryClient } from "./queryClient";

const leave: (() => void)[] = [];
afterEach(() => {
  leave.splice(0).forEach((f) => f());
  queryClient.clear();
  vi.useRealTimers();
});

/** Something on the page that is read with `answer`, which a test changes. */
async function page(key: QueryKey, more: { meta?: Record<string, unknown> } = {}) {
  const answer = vi.fn(async (): Promise<string> => "first");
  const o = new QueryObserver(queryClient, { queryKey: key, queryFn: answer, retry: false, ...more });
  leave.push(o.subscribe(() => {}));
  await vi.waitFor(() => expect(o.getCurrentResult().isFetching).toBe(false));
  return { answer, now: () => o.getCurrentResult(), refresh: (e?: number) => (e === undefined ? answer.mockResolvedValue("second") : answer.mockRejectedValue(new ApiError(e, "no")), queryClient.invalidateQueries({ queryKey: key })) };
}

it("keeps the page through a failed refresh, from when it was loaded, until trying again works", async () => {
  vi.useFakeTimers({ toFake: ["Date"], now: 1000 });
  const a = await page(["a"]);
  vi.setSystemTime(2000);
  const b = await page(["b"]);
  vi.setSystemTime(3000);
  queryClient.setQueryData(["a"], "live"); // an event changes a part of it, and makes the rest no newer
  await b.refresh(503);
  await a.refresh(0);
  expect(a.now()).toMatchObject({ data: "live", isError: false });
  expect(oldData.get()?.error).toMatchObject({ status: 0 });
  expect(oldData.get()?.since).toBeLessThan(2000); // both failed: the oldest counts

  a.answer.mockResolvedValue("second");
  await oldData.retry();
  expect(a.now().data).toBe("second");
  expect(oldData.get()?.since).toBeGreaterThanOrEqual(2000);
  await b.refresh();
  expect(oldData.get()).toBeNull();
});

it.each([401, 403, 404])("takes the page away on %i, also when it was kept before", async (status) => {
  const a = await page(["a"]);
  await a.refresh(503);
  await a.refresh(status);
  expect(a.now()).toMatchObject({ data: undefined, isError: true });
  expect(oldData.get()).toBeNull();
});

it("leaves a failure to a screen that decides by it, and to one that has nothing yet", async () => {
  const a = await page(["a"], { meta: { asks: true } });
  await a.refresh(503);
  expect(a.now()).toMatchObject({ data: "first", isError: true });

  const b = await page(["b"]);
  b.answer.mockRejectedValue(new ApiError(503, "no"));
  await queryClient.resetQueries({ queryKey: ["b"] });
  expect(b.now()).toMatchObject({ data: undefined, isError: true });
  expect(oldData.get()).toBeNull();
});

it("says nothing old of a page that was reloaded from nothing, or left", async () => {
  const a = await page(["a"]);
  await a.refresh(503);
  await queryClient.resetQueries({ queryKey: ["a"] });
  expect(oldData.get()).toBeNull();

  const b = await page(["b"]);
  await b.refresh(503);
  expect(oldData.get()).not.toBeNull();
  leave.pop()!();
  expect(oldData.get()).toBeNull();
});

it("does not take a list for fresh because its next page came", async () => {
  const answer = vi.fn(async ({ pageParam }: { pageParam: number }) => pageParam);
  const o = new InfiniteQueryObserver(queryClient, { queryKey: ["list"], queryFn: answer, initialPageParam: 1, getNextPageParam: (n: number) => n + 1, retry: false });
  leave.push(o.subscribe(() => {}));
  await vi.waitFor(() => expect(o.getCurrentResult().isFetching).toBe(false));
  answer.mockRejectedValueOnce(new ApiError(503, "no"));
  await o.fetchNextPage();
  expect(o.getCurrentResult()).toMatchObject({ data: { pages: [1] }, isFetchNextPageError: true }); // its end says it
  expect(oldData.get()).toBeNull();

  answer.mockRejectedValueOnce(new ApiError(503, "no"));
  await o.refetch();
  await o.fetchNextPage();
  expect(o.getCurrentResult().data?.pages).toEqual([1, 2]);
  expect(oldData.get()).not.toBeNull();
  await oldData.retry();
  expect(oldData.get()).toBeNull();
});
