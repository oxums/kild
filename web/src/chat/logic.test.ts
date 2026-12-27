import { describe, expect, it } from "vitest";
import { ApiError } from "@/api/api";
import type { ChatInstance, ChatSubscription } from "./api";
import { blankSub, channelProblem, chatCommand, cleanSub, clock, linkErrorKind, refusedText, setupSteps, stepsDone, subHealth, subKey, subTitle, validateSub, withSub } from "./logic";

const inst = (over: Partial<ChatInstance> = {}): ChatInstance => ({
  id: "cmp_discord",
  name: "Kild bot",
  component: "chat/discord",
  platform: "discord",
  interactionsUrl: "https://kild.example.com/v1/chat/cmp_discord/interactions",
  needsPublicUrl: false,
  interactionsSetting: "Developer Portal › General Information › Interactions Endpoint URL",
  scopes: "bot applications.commands",
  maxText: 2000,
  commandPrefix: "/",
  running: true,
  ...over,
});

describe("setupSteps", () => {
  it("lists the Discord steps with the URL to copy", () => {
    const s = setupSteps(inst(), false);
    expect(s.map((x) => x.id)).toEqual(["app", "url", "scopes", "install", "link"]);
    expect(s[1]!.copy?.value).toBe("https://kild.example.com/v1/chat/cmp_discord/interactions");
    expect(stepsDone(s)).toBe(0);
  });
  it("blocks the URL step without a public URL", () => {
    const s = setupSteps(inst({ interactionsUrl: "", needsPublicUrl: true }), true);
    const url = s.find((x) => x.id === "url")!;
    expect(url.state).toBe("blocked");
    expect(url.copy).toBeUndefined();
    expect(url.blocked).toContain("server.public_url");
  });
  it("marks steps done after a passing test", () => {
    expect(stepsDone(setupSteps(inst(), true))).toBe(5);
    // A private address keeps the URL step blocked even after a test.
    expect(setupSteps(inst({ needsPublicUrl: true }), true).find((x) => x.id === "url")!.state).toBe("blocked");
  });
  it("has Slack's own steps and a short fake list", () => {
    expect(setupSteps(inst({ component: "chat/slack", platform: "slack" }), false)[0]!.href).toBe("https://api.slack.com/apps");
    const slack = setupSteps(inst({ component: "chat/slack", platform: "slack", commandPrefix: "/kild-", appManifest: "{}" }), false);
    expect(slack.find((x) => x.id === "url")!.copy).toEqual({ label: "App manifest", value: "{}" });
    expect(slack.map((x) => x.id)).toEqual(["app", "url", "install", "link"]); // the manifest has the scopes
    expect(slack.find((x) => x.id === "link")!.body).toContain("`/kild-link`");
    expect(setupSteps(inst({ component: "chat/fake", platform: "fake" }), false).map((x) => x.id)).toEqual(["app", "url", "link"]);
  });
});

describe("chatCommand", () => {
  it("names a command as its platform types it, or on both when it isn't known", () => {
    expect(chatCommand("link", "/k-")).toBe("`/k-link`");
    expect(chatCommand("link")).toBe("`/link` (Discord) or `/kild-link` (Slack)");
    expect(setupSteps(inst({ commandPrefix: "/k-" }), false).find((x) => x.id === "install")!.body).toContain("`/k-status`");
  });
});

describe("channelProblem", () => {
  it("checks ids per platform", () => {
    expect(channelProblem("discord", "1234567890123456789")).toBeNull();
    expect(channelProblem("discord", "general")).toMatch(/digits/);
    expect(channelProblem("slack", "C0123ABCDEF")).toBeNull();
    expect(channelProblem("slack", "c0123abcdef")).toMatch(/start with C/);
    expect(channelProblem("fake", "anything")).toBeNull();
    expect(channelProblem("discord", "  ")).toMatch(/Paste/);
    expect(channelProblem("slack", "#deploys")).toMatch(/not its name/);
  });
});

describe("subscriptions", () => {
  const a: ChatSubscription = { ...blankSub("cmp_discord"), id: "nch_1", channel: "1234567890123456789", channelName: "deploys" };
  const b: ChatSubscription = { ...blankSub("cmp_slack"), channel: "C0123ABCDEF" };

  it("keys rows by id, or instance and channel while new", () => {
    expect(subKey(a)).toBe("nch_1");
    expect(subKey(b)).toBe("cmp_slack|C0123ABCDEF");
  });
  it("titles with the name when there is one", () => {
    expect(subTitle(a)).toBe("#deploys");
    expect(subTitle({ ...a, channelName: "#ops" })).toBe("#ops");
    expect(subTitle(b)).toBe("C0123ABCDEF");
  });
  it("refuses a duplicate channel for the same bot", () => {
    expect(validateSub({ ...a, id: undefined }, "discord", [a]).channel).toMatch(/already posts/);
    expect(validateSub(a, "discord", [b])).toEqual({});
    expect(validateSub({ ...a, instance: "", events: [] }, "discord", []).instance).toBeDefined();
    expect(validateSub({ ...a, events: [] }, "discord", []).events).toBeDefined();
  });
  it("replaces, removes and appends rows", () => {
    const l = [a, b];
    expect(withSub(l, "nch_1", { ...a, enabled: false })[0]!.enabled).toBe(false);
    expect(withSub(l, subKey(b), null)).toEqual([a]);
    expect(withSub(l, null, { ...b, channel: "C999999999" })).toHaveLength(3);
  });
  it("cleans what PUT sends", () => {
    const c = cleanSub({ ...a, channel: " 1234567890123456789 ", channelName: "#deploys ", broken: "x", lastError: "y" });
    expect(c).not.toHaveProperty("broken");
    expect(c).not.toHaveProperty("lastError");
    expect(c.channel).toBe("1234567890123456789");
    expect(c.channelName).toBe("deploys");
  });
  it("says how a row is doing", () => {
    expect(subHealth({ enabled: false, broken: "gone" })).toBe("off");
    expect(subHealth({ enabled: true, broken: "gone" })).toBe("broken");
    expect(subHealth({ enabled: true, lastError: "429" })).toBe("failing");
    expect(subHealth({ enabled: true })).toBe("ok");
  });
});

describe("links", () => {
  it("classifies link errors", () => {
    expect(linkErrorKind(new ApiError(404, "gone", undefined, "link_gone"))).toBe("gone");
    expect(linkErrorKind(new ApiError(409, "taken", undefined, "already_linked"))).toBe("taken");
    expect(linkErrorKind(new ApiError(403, "s", undefined, "session_required"))).toBe("session");
    expect(linkErrorKind(new ApiError(404, "off", undefined, "feature_off"))).toBe("off");
    expect(linkErrorKind(new ApiError(401, "who"))).toBe("signin");
    expect(linkErrorKind(new Error("boom"))).toBe("other");
  });
  it("counts down in mm:ss", () => {
    const now = Date.parse("2026-01-01T00:00:00Z");
    expect(clock("2026-01-01T00:09:05Z", now)).toBe("9:05");
    expect(clock("2025-12-31T23:59:00Z", now)).toBe("0:00");
  });
  it("only mentions refused requests when there were some", () => {
    expect(refusedText(0)).toBeNull();
    expect(refusedText(1)).toMatch(/^1 interaction request refused/);
    expect(refusedText(3)).toMatch(/3 interaction requests/);
  });
});
