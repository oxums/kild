// The notifications contract (core/notify, core/api/ops_notify*.go). JSON,
// camelCase; times are RFC 3339.

export type Severity = "info" | "warning" | "critical";
/** chat: a project's Discord or Slack channel through a chat/* bot (D209), managed in the Chat section, not ChannelEditor. */
export type ChannelType = "email" | "slack" | "discord" | "webhook" | "inapp" | "chat";
export type ChannelScope = "user" | "project";

export interface EventType {
  name: string;
  /** "Alerts", "Deployments", "Previews", "Updates", "Webhooks", "Security", "Custom"… */
  group: string;
  title: string;
  description: string;
  severity: Severity;
}

export interface InboxItem {
  id: string;
  event: string;
  severity: Severity;
  title: string;
  body?: string;
  /** Dashboard path ("/p/…") or absolute URL. */
  link?: string;
  projectId?: string;
  environmentId?: string;
  resourceId?: string;
  fields?: Record<string, string>;
  read: boolean;
  readAt?: string;
  createdAt: string;
}

export interface InboxPage {
  items: InboxItem[];
  next?: string;
  unread: number;
}

export interface UnreadCount {
  /** Capped at notify.inbox.unread_cap (default 100). */
  unread: number;
}

export interface Channel {
  id: string;
  scope: ChannelScope;
  scopeId: string;
  name: string;
  type: ChannelType;
  enabled: boolean;
  /** Email: empty on a user channel = the user's own address. */
  emails?: string[];
  /** Slack/Discord/webhook: masked for display, never the full secret URL. */
  url?: string;
  /** Chat only: the chat/* instance whose bot posts, the platform's channel id and name, and whether deployments show live. */
  chatInstance?: string;
  chatChannel?: string;
  chatChannelName?: string;
  chatDeployments?: boolean;
  /** Patterns: "*", "alert.*", "deployment.failed". */
  events: string[];
  minSeverity: Severity;
  /** User channels only: only these projects (empty = all I can read). */
  projectIds?: string[];
  /** Only these environments (empty = all). */
  environmentIds?: string[];
  lastSuccessAt?: string;
  lastErrorAt?: string;
  /** What happened, why, how to fix. */
  lastError?: string;
  /** Consecutive failed deliveries. */
  failures: number;
  createdAt: string;
  updatedAt: string;
}

export interface ChannelCreated extends Channel {
  /** Generic webhook only: the whsec_… signing secret, shown once. */
  secret?: string;
}

export interface ChannelInput {
  name: string;
  type: ChannelType;
  enabled?: boolean;
  emails?: string[];
  /** On PATCH: omitted or "" keeps the stored one. */
  url?: string;
  events?: string[];
  minSeverity?: Severity;
  projectIds?: string[];
  environmentIds?: string[];
}

export interface TestResult {
  ok: boolean;
  status?: number;
  durationMs: number;
  message: string;
  fix?: string;
}

export interface QuietHours {
  enabled: boolean;
  /** "22:00" */
  start: string;
  /** "07:00" */
  end: string;
  /** IANA time zone. */
  timezone: string;
}

export interface Prefs {
  /** Event patterns never delivered to me (any channel, in-app too). */
  muted: string[];
  quietHours: QuietHours;
}

export interface ProjectNotificationInput {
  event?: string;
  severity?: Severity;
  title: string;
  body?: string;
  link?: string;
  environmentId?: string;
  resourceId?: string;
  fields?: Record<string, string>;
  dedupKey?: string;
}
