// The edge gate's action cards in the rule editor (D197, D198): a rate limit
// as one sentence ("Allow 100 requests per minute per client address, burst
// 20. When over: Reject"), Cloudflare's rate limiting rule builder and the
// IETF RateLimit fields in words; and a challenge (automatic or a checkbox,
// how long a pass lasts, tie it to the address) with the Cap provider's state
// and, when none is linked, "Deploy a Cap instance". A challenge that can
// catch API calls says so: programs cannot solve it and get 403.
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { ShieldAlert, ShieldCheck, Sparkles } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId } from "react";
import type { Action, Cond } from "./api";
import { useReduce, useSpring } from "@/lib/motion";
import { deployTemplate } from "@/templates/ops";
import { Button, buttonVariants } from "@/ui/button";
import { Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { clearanceText, looksLikeApi } from "./gate";
import { gateApi, providerKey } from "./gateApi";

const num = (v: string) => {
  const n = Number(v);
  return v.trim() === "" || !Number.isFinite(n) ? undefined : Math.max(0, Math.round(n));
};
const word = "text-xs text-fg-muted";

export function RateLimitFields({ a, set }: { a: Action; set(a: Partial<Action>): void }) {
  const key = a.key ?? "ip";
  const kind = key.startsWith("header:") ? "header" : key;
  return (
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-center gap-1.5">
        <span className={word}>Allow</span>
        <Input value={a.rate ?? ""} inputMode="numeric" onChange={(e) => set({ rate: num(e.target.value) })} className="w-20 tabular-nums" aria-label="Requests" placeholder="100" />
        <span className={word}>requests per</span>
        <Select<"second" | "minute" | "hour" | "day">
          aria-label="Period"
          value={a.per ?? "minute"}
          onChange={(v) => set({ per: v })}
          items={[
            { value: "second", label: "second" },
            { value: "minute", label: "minute" },
            { value: "hour", label: "hour" },
            { value: "day", label: "day" },
          ]}
          className="w-28"
        />
        <span className={word}>per</span>
        <Select<string>
          aria-label="Counted per"
          value={kind}
          onChange={(v) => set({ key: v === "header" ? "header:X-Api-Key" : v })}
          items={[
            { value: "ip", label: "client address", description: "IPv6 grouped by network (gate.rate.ipv6_prefix)" },
            { value: "token", label: "token", description: "The Authorization header; none: the address" },
            { value: "header", label: "header…", description: "A header's value, e.g. an API key; none: the address" },
          ]}
          className="w-36"
        />
        {kind === "header" && (
          <Input value={key.slice(7)} onChange={(e) => set({ key: `header:${e.target.value}` })} className="w-36" mono aria-label="Header name" placeholder="X-Api-Key" />
        )}
        <span className={word}>, burst</span>
        <Input value={a.burst ?? ""} inputMode="numeric" onChange={(e) => set({ burst: num(e.target.value) })} className="w-16 tabular-nums" aria-label="Burst" placeholder={String(a.rate ?? "")} />
      </div>
      <div className="flex flex-wrap items-center gap-1.5">
        <span className={word}>When over:</span>
        <Segmented
          size="sm"
          aria-label="When over the limit"
          value={a.over ?? "reject"}
          onChange={(v) => set({ over: v, status: v === "reject" ? a.status : undefined })}
          items={[
            { value: "reject", label: `Reject with ${a.status ?? 429}`, title: "429 with Retry-After and the RateLimit headers" },
            { value: "challenge", label: "Challenge", title: "Browsers get the human check; programs get 429" },
            { value: "delay", label: "Slow down", title: "Hold the request up to gate.rate.max_delay, then 429" },
          ]}
        />
      </div>
      <p className="text-2xs text-fg-subtle">
        Counted in each router; counters reset when a router restarts. A changed rule starts counting afresh.
      </p>
    </div>
  );
}

const lifetimes = [
  { value: "0", label: "Instance default" },
  { value: "1800", label: "30 minutes" },
  { value: "3600", label: "1 hour" },
  { value: "43200", label: "12 hours" },
  { value: "86400", label: "1 day" },
  { value: "604800", label: "7 days" },
  { value: "2592000", label: "30 days" },
];

export function ChallengeFields({ a, set, when, projectId, envId }: { a: Action; set(a: Partial<Action>): void; when?: Cond; projectId?: string; envId?: string }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const bindId = useId();
  const scope = projectId ? ({ kind: "project", id: projectId } as const) : ({ kind: "instance" } as const);
  const prov = useQuery({ queryKey: providerKey(scope), queryFn: () => gateApi.provider(scope), staleTime: 30_000 });
  const eff = prov.data?.effective;
  const life = String(a.clearance ?? 0);
  const api = looksLikeApi(when);
  const deploy = async () => {
    if (!envId) return;
    try {
      await deployTemplate(envId, { templateId: "cap", name: "cap" }, "Cap");
      toast({
        title: "Cap is staged",
        description: "Deploy it, make a site key in its dashboard, then link it in Settings › Challenge with http://cap:3000, the site key and its secret.",
        tone: "success",
      });
    } catch {
      // deployTemplate toasted why
    }
  };
  return (
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-center gap-1.5">
        <Segmented
          size="sm"
          aria-label="How visitors pass"
          value={a.mode ?? "auto"}
          onChange={(v) => set({ mode: v })}
          items={[
            { value: "auto", label: "Automatic", title: "The check runs by itself (proof of work); nothing to click" },
            { value: "checkbox", label: "Checkbox", title: "Visitors tick a box first" },
          ]}
        />
        <span className={word}>pass lasts</span>
        <Select<string>
          aria-label="Clearance lifetime"
          value={lifetimes.some((l) => l.value === life) ? life : null}
          placeholder={a.clearance ? clearanceText(a.clearance) : "Instance default"}
          onChange={(v) => set({ clearance: Number(v) || undefined })}
          items={lifetimes}
          className="w-40"
        />
      </div>
      <div className="flex items-center gap-2 text-xs text-fg-muted">
        <Switch id={bindId} checked={!!a.bindAddress} onCheckedChange={(v) => set({ bindAddress: v || undefined })} />
        <label htmlFor={bindId}>Tie the pass to the client address (a visitor who changes network is checked again)</label>
      </div>
      <AnimatePresence initial={false}>
        {api && (
          <motion.p
            key="api"
            initial={{ opacity: 0, height: 0, y: reduce ? 0 : -4 }}
            animate={{ opacity: 1, height: "auto", y: 0 }}
            exit={{ opacity: 0, height: 0 }}
            transition={spring}
            className="flex items-start gap-1.5 overflow-hidden text-xs text-paused"
          >
            <ShieldAlert size={13} className="mt-0.5 shrink-0" aria-hidden />
            This can catch API calls (it does not leave out /api, /v1 or /graphql). Programs cannot solve a challenge and get 403 with X-Kild-Challenge: add a condition “Path is not starts with /api/”.
          </motion.p>
        )}
      </AnimatePresence>
      <div className="flex min-h-8 items-center gap-2 rounded-md bg-tint/[0.04] px-2.5 py-1.5 text-xs">
        {prov.isPending ? (
          <span className="text-fg-subtle">Checking the challenge provider…</span>
        ) : eff ? (
          <>
            <ShieldCheck size={13} className={prov.data?.unreachable ? "text-paused" : "text-live"} aria-hidden />
            <span className="min-w-0 flex-1 truncate text-fg-muted">
              Checked by Cap at <span className="font-mono">{eff.url}</span>
              {prov.data?.unreachable && " · not answering; visitors follow challenge.on_unreachable"}
            </span>
          </>
        ) : (
          <>
            <ShieldAlert size={13} className="text-paused" aria-hidden />
            <span className="min-w-0 flex-1 text-fg-muted">No Cap is linked: visitors follow challenge.on_unreachable (they pass, by default).</span>
            {envId && (
              <Button size="xs" icon={Sparkles} onClick={deploy}>
                Deploy a Cap instance
              </Button>
            )}
            <Link to="/settings" hash="challenge.on_unreachable" className={buttonVariants({ size: "xs", variant: "ghost" })}>
              Link one
            </Link>
          </>
        )}
      </div>
    </div>
  );
}
