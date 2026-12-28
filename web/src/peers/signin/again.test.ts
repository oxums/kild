// The password question in front of what outlasts a session: asked once, only
// for this Kild's own answers, and what was asked goes on by itself.
import { beforeEach, expect, it, vi } from "vitest";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { answer, confirming, mayLeave, question } from "./again";

const HERE = `${location.origin}/v1/tokens`;
const answered = (status: number, body: object, url = HERE) => Object.defineProperty(new Response(JSON.stringify(body), { status }), "url", { value: url });
const refused = (url?: string) => answered(403, { code: "confirm_password" }, url);
const signedIn = (s: object) => queryClient.setQueryData(qk.session, { user: { id: "usr_1" }, ...s } as never);
const flush = () => new Promise((r) => setTimeout(r, 0));

let confirmed: boolean;
let bodies: string[];
/** A server that refuses until the password was entered. */
const server = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
  bodies.push(input instanceof Request ? await input.text() : String(init?.body ?? ""));
  return confirmed ? answered(201, { ok: true }) : refused();
});
const send = confirming(server as typeof fetch);

beforeEach(() => {
  confirmed = false;
  bodies = [];
  server.mockClear();
  signedIn({ throughMain: true, mustConfirm: true });
  if (question.get()) answer(false);
});

it("asks once for all that wait, then sends each of them again as it was", async () => {
  const all = [send(HERE, { method: "POST", body: "a" }), send(new Request(HERE, { method: "POST", body: "b" })), send("/v1/tokens", { method: "DELETE" })];
  await flush();
  const id = question.get();
  expect(id).not.toBe(0);
  expect(server).toHaveBeenCalledTimes(3);
  confirmed = true;
  answer(true);
  expect((await Promise.all(all)).map((r) => r.status)).toEqual([201, 201, 201]);
  expect(question.get()).toBe(0);
  expect(bodies.toSorted()).toEqual(["", "", "a", "a", "b", "b"]);
});

it("hands the refusal on when they cancel, and asks anew the next time", async () => {
  const first = send(HERE, { method: "POST", body: "a" });
  await flush();
  const id = question.get();
  answer(false);
  const res = await first;
  expect(res.status).toBe(403);
  expect(await res.json()).toEqual({ code: "confirm_password" });
  expect(server).toHaveBeenCalledTimes(1);
  const second = send(HERE, { method: "POST", body: "a" });
  await flush();
  expect(question.get()).toBeGreaterThan(id);
  answer(false);
  await second;
});

it("never asks for what another Kild answers, or for a session that did not come through the main instance", async () => {
  const quiet = async (p: Promise<Response>) => {
    expect((await p).status).toBe(403);
    expect(question.get()).toBe(0);
  };
  await quiet(send("https://other.example/v1/tokens", { method: "POST" }));
  await quiet(send(new Request("https://other.example/v1/tokens", { method: "POST" })));
  await quiet(confirming(async () => refused("https://other.example/v1/tokens"))(HERE, { method: "POST" })); // sent on to another one
  await quiet(send(HERE)); // reading asks nothing: a page that only opens must not
  await quiet(confirming(async () => answered(403, { code: "forbidden" }))(HERE, { method: "POST" }));
  signedIn({});
  await quiet(send(HERE, { method: "POST" }));
});

it("asks before the browser leaves for a page that would refuse", async () => {
  signedIn({ throughMain: true });
  expect(await mayLeave()).toBe(true);
  signedIn({ throughMain: true, mustConfirm: true });
  const may = mayLeave();
  expect(question.get()).not.toBe(0);
  answer(false);
  expect(await may).toBe(false);
});
