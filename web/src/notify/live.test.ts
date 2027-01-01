import { create } from "@bufbuild/protobuf";
import { QueryClient } from "@tanstack/react-query";
import { afterEach, describe, expect, it } from "vitest";
import { EventSchema } from "@/gen/kild/live/v1/live_pb";
import { jsonBytes } from "@/live/frames";
import { setNotifyApi } from "./api";
import { applyNotifyEvent } from "./live";
import { nk, type Pages } from "./queries";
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
});
