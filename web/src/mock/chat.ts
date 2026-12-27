// Mock chat operations (?mock=1, D209): a Discord bot that answers, a Slack
// bot on a private address (so the "needs a public URL" state shows) and a
// fake one whose component is down; one broken channel; two of your own links
// and one of a teammate's; link tokens that are waiting (any), used ("gone")
// or already linked elsewhere ("taken"); and per-project subscriptions kept in
// memory. Mirrors core/api/ops_chat.go closely enough for every UI branch.
import { ApiError } from "@/api/api";
import type { ChatApi, ChatBroken, ChatIdentity, ChatInstance, ChatSubscription, ChatTestResult } from "@/chat/api";
import { getSetting } from "@/settings/store";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
async function lag() {
  const lo = getSetting("ui.mock.latency_min");
  const hi = getSetting("ui.mock.latency_max");
  await sleep(lo + Math.random() * Math.max(0, hi - lo));
}

const BASE = "https://kild.example.com";
const BROKEN_CHANNEL = "1180000000000000099";

export function mockChat(now: () => number = Date.now): ChatApi {
  const instances: ChatInstance[] = [
    {
      id: "cmp_chat_discord",
      name: "Kild bot",
      component: "chat/discord",
      platform: "discord",
      interactionsUrl: `${BASE}/v1/chat/cmp_chat_discord/interactions`,
      needsPublicUrl: false,
      interactionsSetting: "Developer Portal › your application › General Information › Interactions Endpoint URL",
      scopes: "OAuth2 scopes bot and applications.commands; bot permissions View Channel, Send Messages, Embed Links",
      maxText: 2000,
      commandPrefix: "/",
      running: true,
    },
    {
      id: "cmp_chat_slack",
      name: "Kild for Slack",
      component: "chat/slack",
      platform: "slack",
      interactionsUrl: "http://10.0.0.5:8080/v1/chat/cmp_chat_slack/interactions",
      needsPublicUrl: true,
      publicUrlHelp: "http://10.0.0.5:8080 is a private address, so Discord and Slack cannot reach it. Publish Kild on a public name (Settings › Publishing) and set server.public_url to it.",
      interactionsSetting: "api.slack.com/apps › your app › Interactivity & Shortcuts › Request URL, and the Request URL of every command under Slash Commands (all this URL)",
      scopes: "Bot token scopes commands and chat:write (chat:write.public to post in public channels without inviting the bot)",
      maxText: 3000,
      commandPrefix: "/kild-",
      appManifest: JSON.stringify(
        {
          display_information: { name: "Kild", description: "Run Kild from Slack" },
          features: {
            bot_user: { display_name: "Kild" },
            slash_commands: [
              { command: "/kild-status", description: "See what runs and how it is", usage_hint: "[service] [environment]", url: "http://10.0.0.5:8080/v1/chat/cmp_chat_slack/interactions" },
              { command: "/kild-deploy", description: "Deploy a service's current revision again", usage_hint: "<service> [environment]", url: "http://10.0.0.5:8080/v1/chat/cmp_chat_slack/interactions" },
            ],
          },
        },
        null,
        2,
      ),
      running: true,
    },
    {
      id: "cmp_chat_fake",
      name: "Fake chat",
      component: "chat/fake",
      platform: "fake",
      interactionsUrl: `${BASE}/v1/chat/cmp_chat_fake/interactions`,
      needsPublicUrl: false,
      interactionsSetting: "",
      scopes: "",
      maxText: 4000,
      commandPrefix: "",
      running: false,
      error: "The component does not answer: connection refused. Open it in Settings › Components to see its logs.",
    },
  ];
  const broken: ChatBroken[] = [
    {
      instance: "cmp_chat_discord",
      channel: BROKEN_CHANNEL,
      error: "Discord answered 403 Missing Access: the bot can't see this channel. Give its role View Channel and Send Messages in the channel's permissions, or invite it again with the URL Generator.",
      since: new Date(now() - 5 * 3_600_000).toISOString(),
    },
  ];
  const me = "usr_demo";
  let links: ChatIdentity[] = [
    { id: "cmp_chat_discord|318000000000000001", instance: "cmp_chat_discord", platform: "discord", chatUserId: "318000000000000001", chatUserName: "demo", teamId: "9001", teamName: "Acme", userId: me, userName: "Demo", createdAt: new Date(now() - 12 * 86_400_000).toISOString() },
    { id: "cmp_chat_slack|U0DEMO01", instance: "cmp_chat_slack", platform: "slack", chatUserId: "U0DEMO01", chatUserName: "demo", teamId: "T0ACME", teamName: "acme-eng", userId: me, userName: "Demo", createdAt: new Date(now() - 3 * 86_400_000).toISOString() },
    { id: "cmp_chat_discord|318000000000000002", instance: "cmp_chat_discord", platform: "discord", chatUserId: "318000000000000002", chatUserName: "rio", teamId: "9001", teamName: "Acme", userId: "usr_rio", userName: "Rio Park", createdAt: new Date(now() - 40 * 86_400_000).toISOString() },
  ];
  const subs = new Map<string, ChatSubscription[]>();
  const used = new Set<string>();
  let seq = 0;

  const seed = (projectId: string): ChatSubscription[] => [
    { id: `nch_chat_${projectId}_1`, instance: "cmp_chat_discord", channel: "1180000000000000042", channelName: "deploys", events: ["deployment.*"], minSeverity: "info", environmentIds: [], deployments: true, enabled: true },
    { id: `nch_chat_${projectId}_2`, instance: "cmp_chat_discord", channel: BROKEN_CHANNEL, channelName: "alerts", events: ["alert.*"], minSeverity: "warning", environmentIds: [], deployments: false, enabled: true, broken: broken[0]!.error },
  ];
  const gone = () => new ApiError(404, "This link expired or was used", "Run the link command (/link on Discord, /kild-link on Slack) in chat again for a new one-time link.", "link_gone");

  return {
    async overview() {
      await lag();
      return { instances, broken, refused: 3, links: links.filter((l) => l.userId === me) };
    },
    async test(instance, channel): Promise<ChatTestResult> {
      await lag();
      const i = instances.find((x) => x.id === instance);
      if (!i) throw new ApiError(404, "No such chat instance", `No chat/* instance ${instance} runs. Add one in Settings › Components.`, "not_found");
      if (!i.running) return { ok: false, message: `${i.name} doesn't answer: its component is stopped. Open it in Settings › Components to see its logs and start it.` };
      const botName = i.platform === "slack" ? "kild" : "Kild#4242";
      const teamName = i.platform === "slack" ? "acme-eng" : "Acme";
      if (!channel) return { ok: true, message: i.platform === "discord" ? "Connected as @kild; Kild's 13 commands (/status, /deploy, /logs and more) are registered." : "The bot token works.", botName, teamName };
      if (channel === BROKEN_CHANNEL) return { ok: false, message: `The credentials work, but posting in ${channel} failed: ${broken[0]!.error}`, botName, teamName };
      return { ok: true, message: `Posted a test message in ${channel}.`, botName, teamName, messageId: `msg_${++seq}` };
    },
    async links(all) {
      await lag();
      return all ? links : links.filter((l) => l.userId === me);
    },
    async unlink(id) {
      await lag();
      if (!links.some((l) => l.id === id)) throw new ApiError(404, "Not linked", "That chat account isn't linked any more.", "not_found");
      links = links.filter((l) => l.id !== id);
    },
    async viewLink(token) {
      await lag();
      if (token === "gone" || used.has(token)) throw gone();
      return { platform: token === "slack" ? "slack" : "discord", instance: token === "slack" ? "cmp_chat_slack" : "cmp_chat_discord", chatUserId: "318000000000000077", chatUserName: "sam", teamName: "Acme", commandPrefix: token === "slack" ? "/kild-" : "/", expiresAt: new Date(now() + 10 * 60_000).toISOString() };
    },
    async confirmLink(token) {
      await lag();
      if (token === "gone" || used.has(token)) throw gone();
      if (token === "taken")
        throw new ApiError(409, "That chat account is linked to someone else", "One chat account links to one Kild account. Its owner runs the unlink command (/unlink on Discord, /kild-unlink on Slack) in chat first (or an admin unlinks it in Settings › Chat).", "already_linked");
      used.add(token);
      const platform = token === "slack" ? "slack" : "discord";
      const l: ChatIdentity = { id: `cmp_chat_${platform}|318000000000000077`, instance: `cmp_chat_${platform}`, platform, chatUserId: "318000000000000077", chatUserName: "sam", teamName: "Acme", userId: me, userName: "Demo", createdAt: new Date(now()).toISOString() };
      links = [...links.filter((x) => x.id !== l.id), l];
      return l;
    },
    async subscriptions(projectId) {
      await lag();
      if (!subs.has(projectId)) subs.set(projectId, seed(projectId));
      return subs.get(projectId)!;
    },
    async putSubscriptions(projectId, list) {
      await lag();
      const seen = new Set<string>();
      for (const s of list) {
        if (!instances.some((i) => i.id === s.instance)) throw new ApiError(422, "Invalid input", `no chat instance "${s.instance}": add a Discord or Slack component in Settings › Components first`, "invalid");
        const k = `${s.instance}|${s.channel}`;
        if (seen.has(k)) throw new ApiError(422, "Invalid input", `channel ${s.channel} is listed twice for the same bot`, "invalid");
        seen.add(k);
      }
      const next = list.map((s) => ({ ...s, id: s.id || `nch_chat_${++seq}`, events: s.events?.length ? s.events : ["*"], minSeverity: s.minSeverity ?? "warning", broken: broken.find((b) => b.instance === s.instance && b.channel === s.channel)?.error }));
      subs.set(projectId, next);
      return next;
    },
  };
}
