// The card's menu offers the runtime entries that fit the state.
import { afterEach, expect, it, vi } from "vitest";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { runtimeMenu } from "./menus";

vi.mock("@/actions/registry", () => ({ actionItem: (id: string) => ({ kind: "item", label: id, onSelect: () => {} }) }));
afterEach(() => queryClient.clear());

const menu = (r: object) => {
  queryClient.setQueryData(qk.env("env"), { resources: [{ id: "r", config: {}, ...r }] } as never);
  return runtimeMenu("env", "r").map((e) => "label" in e && e.label);
};

it.each([
  ["a running service", { kind: "service", status: { state: "active" } }, ["service.sleep", "service.pause"]],
  ["a sleeping one", { kind: "service", status: { state: "sleeping" } }, ["service.wake"]],
  ["a paused one", { kind: "service", status: { state: "paused" } }, ["service.resume"]],
  ["one on a schedule", { kind: "service", config: { cronSchedule: "0 * * * *" }, status: { state: "active" } }, ["service.runCron", "service.cronRuns"]],
  ["a function", { kind: "function", status: { state: "active" } }, ["service.pause"]],
  ["a database", { kind: "database", status: { state: "active" } }, []],
])("%s", (_, r, want) => expect(menu(r)).toEqual(want));
