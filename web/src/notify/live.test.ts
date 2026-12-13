import { create } from "@bufbuild/protobuf";
import { QueryClient } from "@tanstack/react-query";
import { afterEach, describe, expect, it } from "vitest";
import { EventSchema } from "@/gen/kild/live/v1/live_pb";
import { jsonBytes } from "@/live/frames";
import { setNotifyApi, type NotifyApi } from "./api";
import { applyNotifyEvent, wantsToast } from "./live";
import { markAllRead, markRead, nk, removeNotifications, type Pages } from "./queries";
import type { InboxItem, UnreadCount } from "./types";

const item = (id: string, minutesAgo: number, read = false): InboxItem => ({
  id,
  event: "deployment.failed",
  severity: "critical",
  title: id,
  read,
  createdAt: new Date(Date.UTC(2026, 11, 13, 12) - minutesAgo * 60_000).toISOString(),
});

const pages = (...items: InboxItem[]): Pages => ({ pages: [{ items, unread: items.filter((x) => !x.read).length }], pageParams: [undefined] });
const ev = (kind: string, body: unknown) => create(EventSchema, { topic: "user", kind, id: "", payload: { case: "json", value: jsonBytes(body) } });

function setup() {
  const qc = new QueryClient();
  qc.setQueryData(nk.inbox(false), pages(item("b", 5), item("c", 10, true)));
  qc.setQueryData(nk.inbox(true), pages(item("b", 5)));
  qc.setQueryData<UnreadCount>(nk.unread, { unread: 1 });
  return qc;
}
const ids = (qc: QueryClient, unread: boolean) => qc.getQueryData<Pages>(nk.inbox(unread))!.pages[0]!.items.map((x) => x.id);
const unread = (qc: QueryClient) => qc.getQueryData<UnreadCount>(nk.unread)!.unread;

afterEach(() => setNotifyApi(null));

describe("live events", () => {
  it("puts a new notification on top of every list and counts it once", () => {
    const qc = setup();
    const a = item("a", 1);
    expect(applyNotifyEvent(qc, ev("notification.created", a))).toEqual(a);
    applyNotifyEvent(qc, ev("notification.created", a));
    expect(ids(qc, false)).toEqual(["a", "b", "c"]);
    expect(ids(qc, true)).toEqual(["a", "b"]);
    expect(unread(qc)).toBe(2);
  });

  it("sets the count from notification.changed and refetches lists, but not for its own echo", async () => {
    const qc = setup();
    applyNotifyEvent(qc, ev("notification.changed", { unread: 1 }));
    expect(qc.getQueryState(nk.inbox(false))!.isInvalidated).toBe(false);
    applyNotifyEvent(qc, ev("notification.changed", { unread: 0 }));
    expect(unread(qc)).toBe(0);
    expect(qc.getQueryState(nk.inbox(false))!.isInvalidated).toBe(true);
  });

  it("toasts per ui.notify.toast", () => {
    expect(wantsToast(item("x", 0), "critical")).toBe(true);
    expect(wantsToast({ ...item("x", 0), severity: "info" }, "critical")).toBe(false);
    expect(wantsToast({ ...item("x", 0), severity: "info" }, "all")).toBe(true);
    expect(wantsToast(item("x", 0), "off")).toBe(false);
  });
});

describe("optimistic reads", () => {
  const api = (unreadAfter: number) => ({ markRead: async () => ({ unread: unreadAfter }), markAllRead: async () => ({ unread: 0 }) }) as unknown as NotifyApi;

  it("marks read in every list and trusts the server's count", async () => {
    const qc = setup();
    setNotifyApi(api(0));
    const p = markRead(qc, ["b"]);
    expect(unread(qc)).toBe(0);
    expect(qc.getQueryData<Pages>(nk.inbox(true))!.pages[0]!.items[0]!.read).toBe(true);
    await p;
    expect(unread(qc)).toBe(0);
  });

  it("marks unread", async () => {
    const qc = setup();
    setNotifyApi(api(2));
    await markRead(qc, ["c"], false);
    expect(qc.getQueryData<Pages>(nk.inbox(false))!.pages[0]!.items[1]!.read).toBe(false);
    expect(unread(qc)).toBe(2);
  });

  it("deletes through the bulk endpoint and trusts its count", async () => {
    const qc = setup();
    const calls: string[][] = [];
    setNotifyApi({ removeMany: async (sent: string[]) => (calls.push(sent), { unread: 0 }) } as unknown as NotifyApi);
    await removeNotifications(qc, ["b"]);
    expect(calls).toEqual([["b"]]);
    expect(ids(qc, false)).toEqual(["c"]);
    expect(unread(qc)).toBe(0);
  });

  it("marks everything read", async () => {
    const qc = setup();
    setNotifyApi(api(0));
    await markAllRead(qc);
    expect(qc.getQueryData<Pages>(nk.inbox(false))!.pages[0]!.items.every((x) => x.read)).toBe(true);
    expect(unread(qc)).toBe(0);
  });
});
