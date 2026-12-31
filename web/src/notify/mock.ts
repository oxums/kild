// The in-browser notifications backend (?mock=1), faithful to the contract in
// ./types.ts: an inbox with a few days of history, personal and project
// channels, preferences, and a made-up notification every
// ui.notify.mock_interval on the "user" topic, like core/notify sends them.
//
// Try the failure paths: a channel whose URL contains "fail" fails its test;
// deleting a project channel without its exact name answers 428.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { getSetting } from "@/settings/store";
import { withFields, type NotifyApi } from "./api";
import { covered, newestFirst, validateChannel } from "./logic";
import type { Channel, ChannelInput, EventType, InboxItem, Prefs, Severity } from "./types";

interface State {
  items: InboxItem[];
  channels: Channel[];
  prefs: Prefs;
  next: number;
}

const M = 60_000;
const H = 60 * M;
const D = 24 * H;
const iso = (t: number) => new Date(t).toISOString();
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const fail = (status: number, what: string, detail: string, code?: string) => new ApiError(status, what, detail, code);

export const MOCK_EVENTS: EventType[] = [
  { name: "alert.firing", group: "Alerts", title: "Alert firing", description: "A monitor crossed its threshold.", severity: "critical" },
  { name: "alert.resolved", group: "Alerts", title: "Alert resolved", description: "A firing monitor is back to normal.", severity: "info" },
  { name: "backup.failed", group: "Backups", title: "Backup failed", description: "A scheduled or manual backup didn't finish.", severity: "critical" },
  { name: "backup.restore_test_failed", group: "Backups", title: "Restore test failed", description: "A backup couldn't be restored in the weekly test.", severity: "warning" },
  { name: "custom.message", group: "Custom", title: "Custom message", description: "Sent by your apps through the API.", severity: "info" },
  { name: "database.failover", group: "Databases", title: "Database failed over", description: "The primary of a high-availability group was lost and another member took over, by itself.", severity: "warning" },
  { name: "database.ha.degraded", group: "Databases", title: "Database less protected", description: "A high-availability group lost members or voters for longer than pgha.degraded_after, or is complete again.", severity: "critical" },
  { name: "deployment.crashed", group: "Deployments", title: "Deployment crashed", description: "A running deployment exited and keeps restarting.", severity: "critical" },
  { name: "deployment.failed", group: "Deployments", title: "Deployment failed", description: "A build or the start of a deployment failed.", severity: "critical" },
  { name: "deployment.succeeded", group: "Deployments", title: "Deployment live", description: "A deployment is built and serving.", severity: "info" },
  { name: "preview.created", group: "Previews", title: "Preview created", description: "A pull request got its own environment.", severity: "info" },
  { name: "preview.removed", group: "Previews", title: "Preview removed", description: "A merged or closed pull request's environment is gone.", severity: "info" },
  { name: "preview.waiting_approval", group: "Previews", title: "Preview waits for approval", description: "A fork's pull request waits for someone to approve its build.", severity: "warning" },
  { name: "security.new_signin", group: "Security", title: "New sign-in", description: "Someone signed in to your account from a new device.", severity: "warning" },
  { name: "security.token_created", group: "Security", title: "API token created", description: "A new API token was created on your account.", severity: "info" },
  { name: "timetravel.done", group: "Backups", title: "Environment went back in time", description: "An environment went back to an earlier moment, that was undone, or a copy of it as it was is open.", severity: "info" },
  { name: "timetravel.failed", group: "Backups", title: "Going back in time failed", description: "An environment could not go back to an earlier moment. It runs as before, unless the message says otherwise.", severity: "warning" },
  { name: "timetravel.points_paused", group: "Backups", title: "Points in time missing", description: "An environment gets no points in time for now, or they don't have everything. For example because its disk is nearly full, or a machine does not answer.", severity: "warning" },
  { name: "timetravel.ready", group: "Backups", title: "Ready to go back in time", description: "Every copy of an earlier moment is made and checked, and the environment waits for somebody to say when it switches.", severity: "info" },
  { name: "update.available", group: "Updates", title: "Update available", description: "A new Kild release is out on your channel.", severity: "info" },
  { name: "update.rolled_back", group: "Updates", title: "Update rolled back", description: "A self-update failed its health check and went back.", severity: "warning" },
  { name: "webhook.disabled", group: "Webhooks", title: "Webhook disabled", description: "A webhook failed too often and was turned off.", severity: "warning" },
];

type Template = { event: string; title: string; body: string; link?: (s: MockServer) => string | undefined; fields?: Record<string, string> };

const envLink = (s: MockServer, suffix = "") => {
  const e = s.state.environments[0];
  return e ? `/p/${e.projectId}/e/${e.id}${suffix}` : undefined;
};

const TEMPLATES: Template[] = [
  { event: "deployment.failed", title: "api failed to build", body: "npm ci exited with code 1: package-lock.json is out of sync with package.json. Run npm install locally and commit the lock file.", link: (s) => envLink(s), fields: { service: "api", commit: "a1b2c3d" } },
  { event: "deployment.succeeded", title: "web is live", body: "Built in 48s and serving on web-production.kild.app.", link: (s) => envLink(s), fields: { service: "web" } },
  { event: "alert.firing", title: "High memory on postgres", body: "RAM above 90% for 5 minutes (1.8gb of 2gb). Raise the limit in the service's Settings or find the leak in Metrics.", link: (s) => envLink(s, "/metrics"), fields: { monitor: "postgres memory", value: "91%" } },
  { event: "alert.resolved", title: "High memory on postgres resolved", body: "Back under 90% after 12 minutes.", link: (s) => envLink(s, "/metrics") },
  { event: "deployment.crashed", title: "worker keeps crashing", body: "Exited 3 times in 2 minutes: Error: connect ECONNREFUSED 10.0.0.4:6379. Check that redis is running and REDIS_URL is right.", link: (s) => envLink(s) },
  { event: "preview.created", title: "Preview for #128 is up", body: "“Add billing page” has its own environment.", link: () => "https://github.com/example/shop/pull/128" },
  { event: "backup.failed", title: "Nightly backup of postgres failed", body: "The destination ran out of space (0b free of 50gb). Free space on the backup disk or add another destination in Settings › Backups.", link: () => "/settings?q=backups" },
  { event: "update.available", title: "Kild 0.3.1 is available", body: "Bug fixes for the canvas and faster builds. Update from Settings › Updates.", link: () => "/settings?q=update" },
  { event: "security.new_signin", title: "New sign-in from Firefox on Linux", body: "From 203.0.113.7 (Berlin). If this wasn't you, sign out every session in Settings › Security and change your password.", link: () => "/settings?q=security" },
  { event: "webhook.disabled", title: "Webhook “CI hooks” turned off", body: "It failed 20 times in a row: the endpoint answered 410 Gone. Fix the URL and turn it back on.", link: () => "/settings?q=webhooks" },
  { event: "preview.waiting_approval", title: "Fork PR #131 waits for approval", body: "From an outside contributor: approve it to build with no secrets.", link: () => "https://github.com/example/shop/pull/131" },
  { event: "custom.message", title: "Nightly import finished", body: "Imported 12,408 rows in 3m 12s.", fields: { job: "import", rows: "12408" } },
];

const sevOf = (event: string): Severity => MOCK_EVENTS.find((e) => e.name === event)?.severity ?? "info";

function seed(s: MockServer): State {
  const now = Date.now();
  const project = s.state.projects[0];
  const env = s.state.environments.find((e) => e.projectId === project?.id);
  const ago = [3 * M, 40 * M, 2 * H, 5 * H, 26 * H, 30 * H, 2 * D + 3 * H, 3 * D, 4 * D + 5 * H, 6 * D, 9 * D, 15 * D];
  const items: InboxItem[] = TEMPLATES.map((t, i) => {
    const at = now - ago[i % ago.length]!;
    return {
      id: `ntf_seed${String(i).padStart(2, "0")}`,
      event: t.event,
      severity: sevOf(t.event),
      title: t.title,
      body: t.body,
      link: t.link?.(s),
      projectId: t.link?.(s)?.startsWith("/p/") ? project?.id : undefined,
      environmentId: t.link?.(s)?.startsWith("/p/") ? env?.id : undefined,
      fields: t.fields,
      read: i > 3,
      readAt: i > 3 ? iso(at + 10 * M) : undefined,
      createdAt: iso(at),
    };
  }).sort(newestFirst);
  const base = { failures: 0, createdAt: iso(now - 20 * D), updatedAt: iso(now - 2 * D) };
  const channels: Channel[] = [
    { ...base, id: "nch_inbox", scope: "user", scopeId: s.state.user.id, name: "Inbox", type: "inapp", enabled: true, events: ["*"], minSeverity: "info", lastSuccessAt: iso(now - 3 * M) },
    { ...base, id: "nch_mail", scope: "user", scopeId: s.state.user.id, name: "Email me when it's bad", type: "email", enabled: true, emails: [], events: ["*"], minSeverity: "critical", lastSuccessAt: iso(now - 2 * H) },
    {
      ...base,
      id: "nch_discord",
      scope: "user",
      scopeId: s.state.user.id,
      name: "My Discord",
      type: "discord",
      enabled: false,
      url: "https://discord.com/api/webhooks/…/Qa9x",
      events: ["deployment.*", "update.*"],
      minSeverity: "info",
    },
  ];
  if (project)
    channels.push(
      {
        ...base,
        id: "nch_slack",
        scope: "project",
        scopeId: project.id,
        name: "#ops on Slack",
        type: "slack",
        enabled: true,
        url: "https://hooks.slack.com/…/x9Qa",
        events: ["alert.*", "deployment.failed", "deployment.crashed"],
        minSeverity: "warning",
        lastSuccessAt: iso(now - 40 * M),
      },
      {
        ...base,
        id: "nch_hook",
        scope: "project",
        scopeId: project.id,
        name: "Pager bridge",
        type: "webhook",
        enabled: true,
        url: "https://pager.example.com/…/k1",
        events: ["alert.firing"],
        minSeverity: "critical",
        failures: 3,
        lastSuccessAt: iso(now - 3 * D),
        lastErrorAt: iso(now - 30 * M),
        lastError: "pager.example.com answered 503 Service Unavailable three times in a row, so the alert didn't reach it. Check that the bridge is running, then Send test.",
      },
    );
  return { items, channels, prefs: { muted: ["preview.removed"], quietHours: { enabled: false, start: "22:00", end: "07:00", timezone: Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC" } }, next: 1 };
}

const mask = (url: string) => {
  try {
    const u = new URL(url);
    return `${u.protocol}//${u.host}/…/${url.slice(-4)}`;
  } catch {
    return "…";
  }
};

let instance: NotifyApi | null = null;

export function mockNotify(): NotifyApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockNotify(server));
}

/** For tests. */
export function resetMockNotify() {
  instance = null;
}

export function createMockNotify(server: MockServer, opts: { generate?: boolean } = {}): NotifyApi {
  const holder = server.state as typeof server.state & { notify?: State };
  const st = (): State => (holder.notify ??= seed(server));
  const save = () => server.persist();
  const emit = (kind: string, id: string, body: unknown) => server.publish("user", kind, id, { case: "json", value: jsonBytes(body) });
  const unread = () => ({ unread: Math.min(100, st().items.filter((x) => !x.read).length) });
  const changed = () => emit("notification.changed", "", unread());
  const nextId = (p: string) => `${p}_m${Date.now().toString(36)}${(st().next++).toString(36)}`;

  async function call<T>(fn: () => T): Promise<T> {
    const lo = getSetting("ui.mock.latency_min");
    const hi = getSetting("ui.mock.latency_max");
    await sleep(lo + Math.random() * Math.max(0, hi - lo));
    if (!server.state.signedIn) throw new ApiError(401, "Not signed in", "Your session has ended. Sign in again.");
    const r = fn();
    save();
    return clone(r);
  }

  const scoped = (projectId?: string) => (c: Channel) => (projectId ? c.scope === "project" && c.scopeId === projectId : c.scope === "user");
  const findChannel = (id: string, projectId?: string) => {
    const c = st().channels.find((x) => x.id === id && scoped(projectId)(x));
    if (!c) throw fail(404, "Channel not found", "It may have been deleted in another tab. Reload the list.", "not_found");
    return c;
  };
  const validate = (input: ChannelInput, projectId: string | undefined, editing: boolean) => {
    const errs = validateChannel(input, { scope: projectId ? "project" : "user", editing });
    if (Object.keys(errs).length) throw withFields(fail(422, "Check the channel's fields", Object.values(errs).join(" "), "validation_failed"), errs);
  };

  function deliver(t: Template) {
    const s = st();
    if (covered(s.prefs.muted, t.event)) return;
    const link = t.link?.(server);
    const item: InboxItem = { id: nextId("ntf"), event: t.event, severity: sevOf(t.event), title: t.title, body: t.body, link, fields: t.fields, read: false, createdAt: iso(Date.now()) };
    s.items.unshift(item);
    save();
    emit("notification.created", item.id, item);
  }

  if (opts.generate !== false && typeof window !== "undefined") {
    const tick = () => {
      const every = getSetting("ui.notify.mock_interval");
      setTimeout(tick, every || 10_000);
      if (every && server.state.signedIn) deliver(TEMPLATES[Math.floor(Math.random() * TEMPLATES.length)]!);
    };
    setTimeout(tick, getSetting("ui.notify.mock_interval") || 10_000);
  }

  return {
    inbox: (q) =>
      call(() => {
        const all = st().items.filter((x) => !q.unread || !x.read);
        const from = q.after ? all.findIndex((x) => x.id === q.after) + 1 : 0;
        const limit = q.limit ?? 50;
        const items = all.slice(from, from + limit);
        return { items, next: from + limit < all.length ? items.at(-1)?.id : undefined, unread: unread().unread };
      }),
    unreadCount: () => call(unread),
    markRead: (ids, read = true) =>
      call(() => {
        const set = new Set(ids);
        for (const x of st().items) if (set.has(x.id)) Object.assign(x, { read, readAt: read ? (x.readAt ?? iso(Date.now())) : undefined });
        changed();
        return unread();
      }),
    markAllRead: () =>
      call(() => {
        for (const x of st().items) if (!x.read) Object.assign(x, { read: true, readAt: iso(Date.now()) });
        changed();
        return unread();
      }),
    clearRead: () =>
      call(() => {
        const before = st().items.length;
        st().items = st().items.filter((x) => !x.read);
        changed();
        return { deleted: before - st().items.length };
      }),
    removeMany: (ids) =>
      call(() => {
        if (ids.length < 1 || ids.length > 500) throw withFields(fail(422, "Delete 1 to 500 notifications at a time", `You sent ${ids.length}. Split the list into batches of up to 500.`, "validation_failed"), { ids: "1 to 500 ids" });
        const set = new Set(ids);
        st().items = st().items.filter((x) => !set.has(x.id));
        changed();
        return unread();
      }),

    prefs: () => call(() => st().prefs),
    setPrefs: (p) =>
      call(() => {
        const bad = [p.quietHours.start, p.quietHours.end].find((t) => !/^([01]\d|2[0-3]):[0-5]\d$/.test(t));
        if (bad) throw withFields(fail(422, "Check quiet hours", `“${bad}” isn't a time. Use 24-hour HH:MM, e.g. 22:00.`, "validation_failed"), { quietHours: "Use HH:MM" });
        st().prefs = clone(p);
        return st().prefs;
      }),
    events: () => call(() => MOCK_EVENTS),

    channels: (projectId) => call(() => st().channels.filter(scoped(projectId))),
    createChannel: (input, projectId) =>
      call(() => {
        validate(input, projectId, false);
        const now = iso(Date.now());
        const c: Channel = {
          id: nextId("nch"),
          scope: projectId ? "project" : "user",
          scopeId: projectId ?? server.state.user.id,
          name: input.name.trim(),
          type: input.type,
          enabled: input.enabled ?? true,
          emails: input.type === "email" ? (input.emails ?? []) : undefined,
          url: input.url ? mask(input.url) : undefined,
          events: input.events ?? ["*"],
          minSeverity: input.minSeverity ?? "info",
          projectIds: projectId ? undefined : input.projectIds,
          environmentIds: input.environmentIds,
          failures: 0,
          createdAt: now,
          updatedAt: now,
        };
        (c as Channel & { rawUrl?: string }).rawUrl = input.url;
        st().channels.push(c);
        return { ...c, secret: c.type === "webhook" ? `whsec_${btoa(crypto.randomUUID()).replace(/=+$/, "")}` : undefined };
      }),
    updateChannel: (id, patch, projectId) =>
      call(() => {
        const c = findChannel(id, projectId);
        const merged: ChannelInput = { ...c, ...patch, url: patch.url || "" };
        validate(merged, projectId, true);
        const { url, ...rest } = patch;
        Object.assign(c, rest, url ? { url: mask(url), rawUrl: url } : {}, { updatedAt: iso(Date.now()) });
        if (patch.name) c.name = patch.name.trim();
        return c;
      }),
    deleteChannel: (id, projectId, confirm) =>
      call(() => {
        const c = findChannel(id, projectId);
        if (projectId && confirm !== c.name)
          throw fail(428, "Type the channel's name to delete it", `Deleting a project channel stops its notifications for everyone in the project. Send ?confirm=${c.name} to confirm.`, "confirmation_required");
        st().channels = st().channels.filter((x) => x.id !== id);
      }),
    testChannel: (id, projectId) =>
      call(() => {
        const c = findChannel(id, projectId) as Channel & { rawUrl?: string };
        const bad = /fail/.test(c.rawUrl ?? c.url ?? "") || c.failures > 0;
        const durationMs = 80 + Math.round(Math.random() * 400);
        const at = iso(Date.now());
        if (bad) {
          Object.assign(c, { failures: c.failures + 1, lastErrorAt: at, lastError: `${c.url ?? "The endpoint"} answered 503 Service Unavailable, so the test didn't arrive. Check that the receiver is running and reachable from this server.` });
          return { ok: false, status: 503, durationMs, message: "The endpoint answered 503 Service Unavailable: it's up but refused the message.", fix: "Check that the receiver is running, then Send test again. curl -i -X POST <your URL> from the Kild host shows what it answers." };
        }
        Object.assign(c, { failures: 0, lastSuccessAt: at, lastError: undefined });
        const what = c.type === "email" ? `Sent to ${c.emails?.length ? c.emails.join(", ") : server.state.user.email}` : c.type === "inapp" ? "Delivered to the inbox" : `Delivered: ${c.type === "webhook" ? "200 OK" : "the webhook accepted it"}`;
        if (c.type === "inapp") deliver({ event: "custom.message", title: `Test from “${c.name}”`, body: "If you can read this, the channel works." });
        return { ok: true, status: c.type === "email" || c.type === "inapp" ? undefined : 200, durationMs, message: `${what} in ${durationMs}ms.` };
      }),

    sendProjectNotification: (projectId, input) =>
      call(() => {
        if (!server.state.projects.some((p) => p.id === projectId)) throw fail(404, "Project not found", "It may have been deleted.", "not_found");
        if (!input.title?.trim()) throw withFields(fail(422, "A notification needs a title", "Add a title.", "validation_failed"), { title: "Required" });
        deliver({ event: input.event ?? "custom.message", title: input.title, body: input.body ?? "", link: () => input.link });
        return { deduped: false };
      }),
  };
}
