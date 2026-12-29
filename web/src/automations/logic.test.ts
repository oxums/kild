import { describe, expect, it } from "vitest";
import { ApiError } from "@/api/api";
import type { Automation, AutomationRun, AutomationTrigger, WebhookEventType } from "./api";
import { causeWords, copyName, draftErrors, draftOf, inputOf, linkKind, newDraft, patched, patchOf, plain, repoPath, scheduleWords, sentence, sentenceOf, skippedLine, spent, statusLine, undoOf, why, withoutStar, type Ctx } from "./logic";

const event = (name: string, group: string, title: string): WebhookEventType => ({ name, group, title, description: "", severity: "info", example: {} });
const EVENTS = [event("deployment.failed", "Deployments", "Deployment failed"), event("deployment.crashed", "Deployments", "Service crashed"), event("alert.firing", "Alerts", "Alert firing"), event("dns.drift", "Networking", "DNS record changed by hand"), event("certificate.expired", "Networking", "Uploaded certificate expired")];
const ctx: Ctx = { events: EVENTS, envs: [{ id: "env_p", name: "production" }, { id: "env_s", name: "staging" }] };

const automation = (p: Partial<Automation> = {}): Automation => ({
  id: "auto_1", projectId: "prj_1", environmentId: "env_s", name: "Fix a failed deployment", enabled: true,
  triggers: [{ id: "atr_1", type: "event", events: ["deployment.failed"], environments: ["env_p"] }], prompt: "Fix it.", workspace: { repository: "acme/web" },
  budgetUsd: 10, runAs: "u", createdBy: "u", month: { month: "2026-12", costMicros: 1_200_000, runs: 2 }, skipped: {}, recent: [], version: 3, createdAt: "2026-12-01T00:00:00Z", updatedAt: "2026-12-01T00:00:00Z", ...p,
});
const words = (...triggers: AutomationTrigger[]) => plain(sentence({ name: "Look into it", triggers, repository: "acme/web" }, ctx));
const failed: AutomationTrigger = { type: "event", events: ["deployment.failed"] };
const weekly: AutomationTrigger = { type: "schedule", schedule: "0 9 * * 1", timezone: "Europe/Rome" };
const incoming: AutomationTrigger = { type: "incoming" };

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

describe("the sentence", () => {
  it("says an event, where, what and in which repository", () => {
    expect(plain(sentenceOf(automation(), ctx))).toBe("When a deployment fails in production, fix a failed deployment in acme/web");
  });
  it("joins every mix of triggers with or", () => {
    expect(words(failed, weekly)).toBe("When a deployment fails in any environment or every Monday at 09:00, Europe/Rome, look into it in acme/web");
    expect(words(weekly, failed)).toBe("Every Monday at 09:00, Europe/Rome or when a deployment fails in any environment, look into it in acme/web");
    expect(words(failed, incoming)).toBe("When a deployment fails in any environment or something calls its address, look into it in acme/web");
    expect(words(incoming)).toBe("When something calls its address, look into it in acme/web");
  });
  it("names several events, groups, titles it has no words for, and counts the rest", () => {
    expect(words({ type: "event", events: ["deployment.failed", "alert.firing"] })).toContain("When a deployment fails or an alert fires in any environment");
    expect(words({ type: "event", events: ["deployment.*"] })).toContain("When anything happens in Deployments in any environment");
    expect(words({ type: "event", events: ["dns.drift"] })).toContain("When “DNS record changed by hand” happens in");
    expect(words({ type: "event", events: ["deployment.failed", "deployment.crashed", "alert.firing", "dns.drift", "certificate.expired"] })).toContain("or an alert fires or 2 more events in");
  });
  it("names environments, also one that is gone", () => {
    expect(words({ ...failed, environments: ["env_p", "env_s"] })).toContain("in production or staging,");
    expect(words({ ...failed, environments: ["env_x"] })).toContain("in a deleted environment,");
  });
  it("marks what is not chosen yet, and keeps names that are written in capitals", () => {
    const segs = sentence({ name: "", triggers: [{ type: "event", events: [] }], repository: "" }, ctx);
    expect(segs.filter((s) => typeof s !== "string" && s.empty)).toHaveLength(3);
    expect(plain(sentence({ name: "GitHub triage", triggers: [incoming], repository: "a/b" }, ctx))).toContain(", GitHub triage in");
    expect(plain(sentence({ name: "CI fixes", triggers: [incoming], repository: "a/b" }, ctx))).toContain(", CI fixes in");
  });
});

describe("a schedule in words", () => {
  it.each([
    ["0 9 * * 1", "Europe/Rome", "Every Monday at 09:00, Europe/Rome"],
    ["0 9 * * 1", "", "Every Monday at 09:00, UTC"],
    ["@daily", undefined, "Every day at 00:00, UTC"],
    ["*/15 * * * *", "Europe/Rome", "Every 15 minutes"],
    ["@every 6h", "", "On the schedule @every 6h, UTC"],
  ])("%s", (schedule, timezone, text) => expect(scheduleWords({ schedule, timezone })).toBe(text));
});

describe("a row", () => {
  it("counts what was skipped, and why", () => {
    expect(skippedLine({})).toBe("");
    expect(skippedLine({ hourly: 3 })).toBe("3 skipped over the hourly limit");
    expect(skippedLine({ busy: 3, budget: 2 })).toBe("5 skipped: 3 while one ran and one waited, 2 over the month's budget");
  });
  it("says why it is off before anything else", () => {
    expect(statusLine(automation({ enabled: false, skipped: { busy: 1 }, paused: { by: "kild", reason: "Its owner left.", at: "" } }))).toEqual({ text: "Paused by Kild: Its owner left.", tone: "warn" });
    expect(statusLine(automation({ enabled: false })).text).toBe("Off. Try it, then turn it on.");
    expect(statusLine(automation({ skipped: { own: 1 } })).text).toBe("1 skipped from its own pull request");
  });
  it("says first that a change waits, also while it is off or the next one runs", () => {
    const held = { id: "arun_1", state: "held" as const, at: "" };
    expect(statusLine(automation({ recent: [held] }))).toEqual({ text: "A change waits for you.", tone: "warn" });
    expect(statusLine(automation({ recent: [held, { ...held, id: "arun_2" }], activeRun: "arun_3" })).text).toBe("2 changes wait for you. Running.");
    expect(statusLine(automation({ recent: [held], enabled: false, paused: { by: "kild", reason: "Its owner left.", at: "" } })).text).toBe("A change waits for you. Paused by Kild: Its owner left.");
  });
  it("measures this month's cost, and nothing of the last one", () => {
    const now = Date.parse("2026-12-22T12:00:00Z");
    expect(spent(automation(), now)).toEqual({ label: "$1.20 of $10.00", fill: 0.12 });
    expect(spent(automation({ budgetUsd: 1 }), now).fill).toBe(1);
    expect(spent(automation(), Date.parse("2027-01-01T00:00:00Z"))).toEqual({ label: "$0 of $10.00", fill: 0 });
  });
});

describe("copies", () => {
  it("take the first free name that fits", () => {
    expect(copyName("Fix it", ["Fix it"])).toBe("Fix it copy");
    expect(copyName("Fix it", ["Fix it", "Fix it copy"])).toBe("Fix it copy 2");
    expect(copyName("Fix it copy", ["Fix it", "Fix it copy", "Fix it copy 2"])).toBe("Fix it copy 3");
    expect(copyName("x".repeat(72), [])).toHaveLength(72);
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
  it("takes a repository as people paste it, and keeps a GitLab subgroup", () => {
    const d = draftOf(automation());
    expect(inputOf({ ...d, repository: "https://github.com/acme/api.git" }).workspace.repository).toBe("acme/api");
    expect(inputOf({ ...d, repository: "github.com/acme/api" }).workspace.repository).toBe("acme/api");
    expect(inputOf({ ...d, repository: "group/sub/api" }).workspace.repository).toBe("group/sub/api");
  });
  it.each([
    ["https://gitlab.com/group/sub/project", "group/sub/project"],
    ["https://gitlab.com/group/sub/project/-/merge_requests/3", "group/sub/project"],
    ["gitlab.com/group/sub/project.git", "group/sub/project"],
    ["git@gitlab.example.com:group/sub/project.git", "group/sub/project"],
    ["ssh://git@git.example.com:2222/group/sub/project.git", "group/sub/project"],
    ["https://git.example.com/group/sub/project/-/tree/main", "group/sub/project"],
    ["my.group/sub/app", "my.group/sub/app"],
    ["my.group/app", "my.group/app"],
    ["https://github.com/acme/web/tree/main/src", "acme/web"],
    ["https://github.com/acme/web/pull/3?w=1#top", "acme/web"],
    ["https://token@git.example.com/acme/web/src/branch/main", "acme/web"],
    ["git@github.com:acme/web.git", "acme/web"],
    [" acme/web/ ", "acme/web"],
    ["web", "web"],
  ])("reads the repository in %s", (pasted, path) => expect(repoPath(pasted)).toBe(path));
  it("fills a new one from a starting point, with a free name", () => {
    const start = { id: "s", name: "Update dependencies", description: "", triggers: [{ type: "schedule" as const, schedule: "0 9 * * 1" }], prompt: "Update." };
    const d = newDraft(start, { budgetUsd: 10 }, "env_p", "acme/web", ["Update dependencies"]);
    expect(d.name).toBe("Update dependencies copy");
    expect(d.triggers[0]!.timezone).toBeTruthy();
    expect(draftErrors(d, ["Update dependencies"])).toEqual({});
  });
  it("says what is missing beside its field", () => {
    const e = draftErrors(newDraft(undefined, { budgetUsd: 0 }, "env_p", "web"), []);
    expect(Object.keys(e).sort()).toEqual(["budget", "name", "prompt", "repository", "triggers"]);
  });
  it("never sends the star the server refuses", () => {
    expect(withoutStar(["*"], EVENTS)).toEqual(["deployment.*", "alert.*", "dns.drift", "certificate.expired"]);
  });
});

describe("words from outside", () => {
  it("are text, and a link is followed only to a page here or on the web", () => {
    expect(causeWords({ cause: { type: "manual", event: "deployment.failed", title: "api failed", at: "" } } as AutomationRun)).toBe("By hand, on: api failed");
    expect([linkKind("/p/prj_1"), linkKind("https://example.com"), linkKind("//evil.example"), linkKind("/\\evil.example"), linkKind("javascript://x%0aalert(1)"), linkKind(undefined)]).toEqual(["app", "web", undefined, undefined, undefined, undefined]);
  });
  it("say an error as a sentence", () => {
    expect(why(new ApiError(422, "Not valid", "invalid: it cannot be turned on yet. Automations are off.", "invalid"))).toBe("It cannot be turned on yet. Automations are off.");
    expect(why(new ApiError(403, "Not allowed", "forbidden: you may not write this project", "forbidden"))).toBe("You may not write this project. Ask an owner of the project to give you the editor role.");
  });
});
