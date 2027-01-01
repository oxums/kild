import { describe, expect, it } from "vitest";
import type { Automation, AutomationRun, AutomationTrigger, WebhookEventType } from "./api";
import { causeWords, draftOf, inputOf, linkKind, patched, patchOf, plain, sentence, undoOf, type Ctx } from "./logic";

const event = (name: string, group: string, title: string): WebhookEventType => ({ name, group, title, description: "", severity: "info", example: {} });
const EVENTS = [event("deployment.failed", "Deployments", "Deployment failed"), event("deployment.crashed", "Deployments", "Service crashed"), event("alert.firing", "Alerts", "Alert firing"), event("dns.drift", "Networking", "DNS record changed by hand"), event("certificate.expired", "Networking", "Uploaded certificate expired")];
const ctx: Ctx = { events: EVENTS, envs: [{ id: "env_p", name: "production" }, { id: "env_s", name: "staging" }] };

const automation = (p: Partial<Automation> = {}): Automation => ({
  id: "auto_1", projectId: "prj_1", environmentId: "env_s", name: "Fix a failed deployment", enabled: true,
  triggers: [{ id: "atr_1", type: "event", events: ["deployment.failed"], environments: ["env_p"] }], prompt: "Fix it.", workspace: { repository: "acme/web" },
  budgetUsd: 10, runAs: "u", createdBy: "u", month: { month: "2026-12", costMicros: 1_200_000, runs: 2 }, skipped: {}, recent: [], version: 3, createdAt: "2026-12-01T00:00:00Z", updatedAt: "2026-12-01T00:00:00Z", ...p,
});
const words = (...triggers: AutomationTrigger[]) => plain(sentence({ name: "Look into it", triggers, repository: "acme/web" }, ctx));
const weekly: AutomationTrigger = { type: "schedule", schedule: "0 9 * * 1", timezone: "Europe/Rome" };

describe("errors only an SDK sent", () => {
  it("start one only when its trigger says so, and only one that starts for errors", () => {
    const sent = (t: AutomationTrigger) => inputOf(draftOf(automation({ triggers: [t] }))).triggers[0];
    expect(sent({ type: "event", events: ["issue.new"], sdkErrors: true })).toMatchObject({ sdkErrors: true });
    expect(sent({ type: "event", events: ["issue.new"] })).not.toHaveProperty("sdkErrors");
    expect(sent({ type: "event", events: ["deployment.failed"], sdkErrors: true })).not.toHaveProperty("sdkErrors");
    expect(words({ type: "event", events: ["issue.new"], sdkErrors: true })).toContain("(from SDKs too) in any environment");
    expect(words({ type: "event", events: ["deployment.failed"], sdkErrors: true })).not.toContain("SDK");
  });
});

describe("what a form sends", () => {
  it("is only what changed, with the ids of the triggers that stay and none for a new one", () => {
    const a = automation({ triggers: [{ id: "atr_1", type: "event", events: ["deployment.failed"], environments: ["env_p"] }, { id: "atr_2", type: "incoming", path: "/v1/automations/auto_1/incoming/atr_2" }] });
    const d = draftOf(a);
    expect(patchOf(a, d)).toEqual({});
    expect(patchOf(a, { ...d, budget: "25", name: " Fix  it " })).toEqual({ budgetUsd: 25, name: "Fix it" });
    const p = patchOf(a, { ...d, triggers: [...d.triggers, { key: "new-1", ...weekly }] });
    expect(p).toEqual({ triggers: [{ id: "atr_1", type: "event", events: ["deployment.failed"], environments: ["env_p"] }, { id: "atr_2", type: "incoming" }, { type: "schedule", schedule: "0 9 * * 1", timezone: "Europe/Rome" }] });
    expect(undoOf(a, { name: "Other" })).toEqual({ name: "Fix a failed deployment" });
    // Paths are never sent, and still shown while the change is on its way.
    expect(patched(a, p).triggers.map((t) => t.path)).toEqual([undefined, "/v1/automations/auto_1/incoming/atr_2", undefined]);
  });
});

describe("words from outside", () => {
  it("are text, and a link is followed only to a page here or on the web", () => {
    expect(causeWords({ cause: { type: "manual", event: "deployment.failed", title: "api failed", at: "" } } as AutomationRun)).toBe("By hand, on: api failed");
    expect([linkKind("/p/prj_1"), linkKind("https://example.com"), linkKind("//evil.example"), linkKind("/\\evil.example"), linkKind("javascript://x%0aalert(1)"), linkKind(undefined)]).toEqual(["app", "web", undefined, undefined, undefined, undefined]);
  });
});
