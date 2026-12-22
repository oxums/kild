// Pure logic of connection strings (Redis clients on key-value stores, SQS
// clients on queues): what is staged against what is deployed, the values an
// app gets, which variable names a service gets when it is connected, and the
// snippets. No React and no requests, so every rule is pinned by logic.test.ts.
import type { CompatView, Supported } from "@/gen/api/types.gen";
import { envPrefix } from "@/lib/envnames";

export type CompatKind = "kv" | "queue";
export const isCompatKind = (k?: string): k is CompatKind => k === "kv" || k === "queue";

/** config.compat of a kv or queue resource, the draft included. */
export interface CompatConfig {
  enabled: boolean;
  public: boolean;
  fifo: boolean;
  addresses: string[];
}

export function configOf(config: unknown): CompatConfig {
  const c = ((config as { compat?: Partial<CompatConfig> | null } | undefined)?.compat ?? {}) as Partial<CompatConfig>;
  return { enabled: !!c.enabled, public: !!c.public, fifo: !!c.fifo, addresses: Array.isArray(c.addresses) ? c.addresses : [] };
}

// ---- the section's state ----

/** off, on, or on its way there: staged but not deployed. */
export type Phase = "off" | "turning-on" | "on" | "turning-off";

type Deployed = Pick<CompatView, "enabled" | "public" | "fifo" | "addresses">;
const sameList = (a: readonly string[], b: readonly string[]) => a.length === b.length && a.every((x, i) => x === b[i]);

/** The switches show the draft; this says what is deployed and what waits for a deploy ("" when nothing does). */
export function sectionState(draft: CompatConfig, deployed: Deployed | undefined): { phase: Phase; staged: string } {
  const was = !!deployed?.enabled;
  if (draft.enabled !== was)
    return draft.enabled ? { phase: "turning-on", staged: "Staged: it turns on when you deploy." } : { phase: "turning-off", staged: "Staged: it turns off when you deploy. Open connections close then." };
  if (!was) return { phase: "off", staged: "" };
  if (draft.public !== deployed!.public) return { phase: "on", staged: draft.public ? "Staged: the outside address opens when you deploy." : "Staged: the outside address closes when you deploy." };
  if (draft.fifo !== deployed!.fifo) return { phase: "on", staged: "Staged: the queue's SQS name and URL change when you deploy." };
  if (draft.public && !sameList(draft.addresses, deployed!.addresses)) return { phase: "on", staged: "Staged: the allowed addresses change when you deploy." };
  return { phase: "on", staged: "" };
}

const v4 = /^(25[0-5]|2[0-4]\d|1?\d?\d)(\.(25[0-5]|2[0-4]\d|1?\d?\d)){3}$/;
const isV6 = (s: string) => {
  if (!s.includes(":")) return false;
  try {
    return !!new URL(`http://[${s}]`).host;
  } catch {
    return false;
  }
};

/** Why an allowed address would be refused, or undefined. The server checks it again. */
export function addressProblem(input: string, have: readonly string[]): string | undefined {
  const a = input.trim();
  const [ip = "", bits, more] = a.split("/");
  const max = v4.test(ip) ? 32 : isV6(ip) ? 128 : 0;
  if (!max || more !== undefined || (bits !== undefined && !(/^\d{1,3}$/.test(bits) && Number(bits) <= max))) return "Not an address. Type one like 203.0.113.7, or a range like 203.0.113.0/24.";
  if (have.includes(a)) return "Already in the list.";
  return undefined;
}

// ---- values ----

/** The rows under the string itself, always the same ones, so nothing moves when they get their values. */
export const VARS: Record<CompatKind, readonly string[]> = {
  kv: ["REDIS_URL", "REDIS_HOST", "REDIS_PORT", "REDIS_PASSWORD"],
  queue: ["SQS_QUEUE_URL", "AWS_ENDPOINT_URL_SQS", "AWS_REGION", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"],
};
const PUBLIC: Record<CompatKind, string> = { kv: "REDIS_PUBLIC_URL", queue: "SQS_PUBLIC_QUEUE_URL" };
export const isSecretVar = (name: string) => name === "REDIS_URL" || name === "REDIS_PASSWORD" || name === "AWS_SECRET_ACCESS_KEY";

/** The endpoint of a queue's URL: without its account and name. */
export const endpointOf = (queueUrl: string) => queueUrl.split("/").slice(0, -2).join("/");

/**
 * The variables by the names clients read, from what the server answers (masked or not). `outside`
 * puts the public address in the same names, so an app outside runs the same code with other values.
 */
export function valuesFor(kind: CompatKind, from: Readonly<Record<string, string>>, outside: boolean): Record<string, string> {
  const out: Record<string, string> = {};
  for (const n of VARS[kind]) if (from[n]) out[n] = from[n];
  const pub = from[PUBLIC[kind]];
  if (!outside || !pub) return out;
  if (kind === "queue") return { ...out, SQS_QUEUE_URL: pub, AWS_ENDPOINT_URL_SQS: endpointOf(pub) };
  const at = /@([^:/@]+):(\d+)/.exec(pub);
  return { ...out, REDIS_URL: pub, ...(at ? { REDIS_HOST: at[1]!, REDIS_PORT: at[2]! } : {}) };
}

/** What "Copy connection string" copies: the one URL of a store; a queue needs its five variables, as .env lines. */
export function connectionString(kind: CompatKind, from: Readonly<Record<string, string>>, outside = false): string {
  const v = valuesFor(kind, from, outside);
  return kind === "kv" ? (v.REDIS_URL ?? "") : envFile(v);
}

export const envFile = (v: Readonly<Record<string, string>>) => Object.entries(v).map(([k, x]) => `${k}=${x}`).join("\n");

// ---- connecting a service ----

/** The environment variable names a service's client reads. */
export interface Names {
  url: string;
  endpoint: string;
  region: string;
  keyId: string;
  secret: string;
}
export const DEFAULT_NAMES: Record<CompatKind, Names> = {
  kv: { url: "REDIS_URL", endpoint: "", region: "", keyId: "", secret: "" },
  queue: { url: "SQS_QUEUE_URL", endpoint: "AWS_ENDPOINT_URL_SQS", region: "AWS_REGION", keyId: "AWS_ACCESS_KEY_ID", secret: "AWS_SECRET_ACCESS_KEY" },
};
/** The names of a queue's key pair on a service whose AWS_ names belong to something else. */
export const SQS_NAMES: Names = { ...DEFAULT_NAMES.queue, keyId: "SQS_ACCESS_KEY_ID", secret: "SQS_SECRET_ACCESS_KEY" };

/** The SDKs find the key pair by themselves only under its AWS_ names. */
export const isExplicit = (kind: CompatKind, n: Names) => kind === "queue" && n.keyId !== DEFAULT_NAMES.queue.keyId;

type Source = { name: string; hostname?: string };
const escape = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

/** Whether a variable's value is a reference to one key of a resource: ${{ jobs.SQS_QUEUE_URL }}. */
export function refersTo(value: string | undefined, r: Source, key: string): boolean {
  if (!value) return false;
  const names = [r.name, r.hostname].filter((n): n is string => !!n).map(escape);
  return new RegExp(`\\$\\{\\{\\s*(?:${names.join("|")})\\.${key}\\s*\\}\\}`).test(value);
}

export interface Choice {
  /** What to stage: variable name → the store's or queue's exported key. */
  variables: Record<string, string>;
  names: Names;
  /** The service must pass the key pair itself: its AWS_ names belong to something else. */
  explicit: boolean;
  /** The service reads the string already; nothing to stage. */
  already: boolean;
}

/**
 * The variables that give a service a connection string, without ever replacing one it has:
 * - the usual names (REDIS_URL, SQS_QUEUE_URL, AWS_…) where they are free;
 * - AWS_ACCESS_KEY_ID or AWS_SECRET_ACCESS_KEY taken (a bucket's, or its own): the pair as SQS_ACCESS_KEY_ID and
 *   SQS_SECRET_ACCESS_KEY, both of them, because half a pair of each signs nothing;
 * - a name taken by another store or queue: the same with this one's name in front (JOBS_SQS_QUEUE_URL);
 * - AWS_REGION, and an AWS_ENDPOINT_URL_SQS that points at Kild already: left as they are, any region works.
 */
export function chooseVariables(kind: CompatKind, r: Source, existing: Readonly<Record<string, string | undefined>>): Choice {
  const has = (n: string) => Object.hasOwn(existing, n);
  const free = (n: string, key: string) => !has(n) || refersTo(existing[n], r, key);
  const prefix = envPrefix(r.name, kind) || (kind === "kv" ? "KV" : "QUEUE");
  /** `name`, or it with the resource's name in front, then a number: the first one that replaces nothing. */
  const pick = (name: string, key: string) => {
    if (free(name, key)) return name;
    let n = `${prefix}_${name}`;
    for (let i = 2; !free(n, key); i++) n = `${prefix}_${name}_${i}`;
    return n;
  };
  const main = DEFAULT_NAMES[kind].url;
  const already = Object.values(existing).some((v) => refersTo(v, r, main));
  if (kind === "kv") {
    const url = pick(main, main);
    return { variables: { [url]: main }, names: { ...DEFAULT_NAMES.kv, url }, explicit: false, already };
  }
  const d = DEFAULT_NAMES.queue;
  const url = pick(d.url, d.url);
  const variables: Record<string, string> = { [url]: d.url };
  // Every queue of Kild answers at the same endpoint, so another queue's reference serves this one too.
  const kild = /\.AWS_ENDPOINT_URL_SQS\s*\}\}/.test(existing[d.endpoint] ?? "");
  const endpoint = kild ? d.endpoint : pick(d.endpoint, d.endpoint);
  if (!kild) variables[endpoint] = d.endpoint;
  if (!has(d.region)) variables[d.region] = d.region;
  const usual = free(d.keyId, d.keyId) && free(d.secret, d.secret);
  const keyId = usual ? d.keyId : pick(SQS_NAMES.keyId, SQS_NAMES.keyId);
  const secret = usual ? d.secret : pick(SQS_NAMES.secret, SQS_NAMES.secret);
  variables[keyId] = usual ? d.keyId : SQS_NAMES.keyId;
  variables[secret] = usual ? d.secret : SQS_NAMES.secret;
  return { variables, names: { url, endpoint, region: d.region, keyId, secret }, explicit: !usual, already };
}

// ---- supported commands ----

/** The commands or actions matching a search (name, group or summary), grouped in the server's order. */
export function groupSupported(list: readonly Supported[], query: string): { group: string; items: Supported[] }[] {
  const q = query.trim().toLowerCase();
  const out: { group: string; items: Supported[] }[] = [];
  for (const s of list) {
    if (q && !`${s.name} ${s.group} ${s.summary}`.toLowerCase().includes(q)) continue;
    const g = out.find((x) => x.group === s.group);
    if (g) g.items.push(s);
    else out.push({ group: s.group, items: [s] });
  }
  return out;
}

// ---- snippets ----

export type Lang = "node" | "python" | "go" | "cli" | "celery";
export const LANGS: Record<CompatKind, { value: Lang; label: string }[]> = {
  kv: [
    { value: "node", label: "Node" },
    { value: "python", label: "Python" },
    { value: "go", label: "Go" },
    { value: "cli", label: "redis-cli" },
  ],
  queue: [
    { value: "node", label: "Node" },
    { value: "python", label: "Python" },
    { value: "go", label: "Go" },
    { value: "cli", label: "aws" },
    { value: "celery", label: "Celery" },
  ],
};

/** A ready-to-paste example. It reads the variables by name and never holds a secret. */
export function snippet(kind: CompatKind, lang: Lang, o: { names?: Names; fifo?: boolean; queue?: string; outside?: boolean } = {}): string {
  const n = o.names ?? DEFAULT_NAMES[kind];
  return kind === "kv" ? redis(lang, n.url, !!o.outside) : sqs(lang, n, !!o.fifo, o.queue || "jobs");
}

// From outside, the router finds the store by the name in the TLS handshake (SNI), which redis-cli and ioredis send only when told to.
function redis(lang: Lang, url: string, outside: boolean): string {
  switch (lang) {
    case "python":
      return `import os
import redis

r = redis.from_url(os.environ["${url}"])
r.set("user:42", "Ada", ex=3600)
print(r.get("user:42"))`;
    case "go":
      return `import "github.com/redis/go-redis/v9"

opt, err := redis.ParseURL(os.Getenv("${url}"))
if err != nil { log.Fatal(err) }
rdb := redis.NewClient(opt)
err = rdb.Set(ctx, "user:42", "Ada", time.Hour).Err()
name, err := rdb.Get(ctx, "user:42").Result()`;
    case "cli":
      if (outside)
        return `redis-cli --sni "$REDIS_HOST" -u "$${url}" SET user:42 Ada EX 3600
redis-cli --sni "$REDIS_HOST" -u "$${url}" GET user:42`;
      return `redis-cli -u "$${url}" SET user:42 Ada EX 3600
redis-cli -u "$${url}" GET user:42`;
    default:
      return `import Redis from "ioredis";

const redis = new Redis(process.env.${url}${outside ? `, {\n  tls: { servername: new URL(process.env.${url}).hostname },\n}` : ""});
await redis.set("user:42", "Ada", "EX", 3600);
console.log(await redis.get("user:42"));`;
  }
}

function sqs(lang: Lang, n: Names, fifo: boolean, queue: string): string {
  const d = DEFAULT_NAMES.queue;
  const own = isExplicit("queue", n);
  const ep = n.endpoint !== d.endpoint; // the SDKs read only AWS_ENDPOINT_URL_SQS by themselves
  const auto = own ? `The key pair is passed by hand: this service's AWS_ keys belong to something else.` : `The SDK reads the endpoint, region and key pair from its AWS_ variables.`;
  switch (lang) {
    case "python": {
      const args = [...(ep ? [`    endpoint_url=os.environ["${n.endpoint}"],`] : []), ...(own ? [`    aws_access_key_id=os.environ["${n.keyId}"],`, `    aws_secret_access_key=os.environ["${n.secret}"],`] : [])];
      return `import os
import boto3

# ${auto}
sqs = boto3.client(${args.length ? `\n    "sqs",\n    region_name=os.environ["${n.region}"],\n${args.join("\n")}\n` : `"sqs", region_name=os.environ["${n.region}"]`})
url = os.environ["${n.url}"]
sqs.send_message(QueueUrl=url, MessageBody="hello"${fifo ? `, MessageGroupId="orders", MessageDeduplicationId="order-42"` : ""})
for m in sqs.receive_message(QueueUrl=url, WaitTimeSeconds=20).get("Messages", []):
    sqs.delete_message(QueueUrl=url, ReceiptHandle=m["ReceiptHandle"])`;
    }
    case "go": {
      const opts = [...(ep ? [`\to.BaseEndpoint = aws.String(os.Getenv("${n.endpoint}"))`] : []), ...(own ? [`\to.Credentials = credentials.NewStaticCredentialsProvider(os.Getenv("${n.keyId}"), os.Getenv("${n.secret}"), "")`] : [])];
      return `// github.com/aws/aws-sdk-go-v2: aws, config${own ? ", credentials" : ""}, service/sqs
// ${auto}
cfg, err := config.LoadDefaultConfig(ctx)
if err != nil { log.Fatal(err) }
client := sqs.NewFromConfig(cfg${opts.length ? `, func(o *sqs.Options) {\n${opts.join("\n")}\n}` : ""})
_, err = client.SendMessage(ctx, &sqs.SendMessageInput{
\tQueueUrl:    aws.String(os.Getenv("${n.url}")),
\tMessageBody: aws.String("hello"),${fifo ? `\n\tMessageGroupId:         aws.String("orders"),\n\tMessageDeduplicationId: aws.String("order-42"),` : ""}
})`;
    }
    case "cli":
      return `${own ? `# ${auto}\nexport AWS_ACCESS_KEY_ID="$${n.keyId}" AWS_SECRET_ACCESS_KEY="$${n.secret}"\n` : ""}aws sqs send-message --endpoint-url "$${n.endpoint}" --region "$${n.region}" \\
  --queue-url "$${n.url}" --message-body hello${fifo ? " \\\n  --message-group-id orders --message-deduplication-id order-42" : ""}
aws sqs receive-message --endpoint-url "$${n.endpoint}" --region "$${n.region}" \\
  --queue-url "$${n.url}" --wait-time-seconds 20`;
    case "celery":
      return `import os
from celery import Celery

${ep ? `os.environ["AWS_ENDPOINT_URL_SQS"] = os.environ["${n.endpoint}"]\n` : ""}app = Celery("tasks", broker="sqs://")
app.conf.task_default_queue = "${queue}"
app.conf.broker_transport_options = {
    "region": os.environ["${n.region}"],
    # Celery uses this queue and never lists or creates one.
    "predefined_queues": {
        "${queue}": {
            "url": os.environ["${n.url}"],
            "access_key_id": os.environ["${n.keyId}"],
            "secret_access_key": os.environ["${n.secret}"],
        },
    },
}`;
    default: {
      const args = [...(ep ? [`  endpoint: process.env.${n.endpoint},`] : []), ...(own ? [`  credentials: {`, `    accessKeyId: process.env.${n.keyId},`, `    secretAccessKey: process.env.${n.secret},`, `  },`] : [])];
      return `import { ReceiveMessageCommand, SendMessageCommand, SQSClient } from "@aws-sdk/client-sqs";

// ${auto}
const sqs = new SQSClient(${args.length ? `{\n${args.join("\n")}\n}` : "{}"});
const QueueUrl = process.env.${n.url};
await sqs.send(new SendMessageCommand({ QueueUrl, MessageBody: "hello"${fifo ? `, MessageGroupId: "orders", MessageDeduplicationId: "order-42"` : ""} }));
const { Messages = [] } = await sqs.send(new ReceiveMessageCommand({ QueueUrl, WaitTimeSeconds: 20 }));`;
    }
  }
}

/** A queue's name as SQS clients see it, from its URL: Celery wants the same one, .fifo included. */
export const sqsName = (queueUrl: string | undefined) => queueUrl?.split("/").at(-1) || undefined;
