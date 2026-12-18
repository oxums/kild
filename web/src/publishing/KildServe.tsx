// "Also serve Kild through Cloudflare Tunnel / Tailscale" (D138): one row per
// exposure in Settings › Networking › Publishing. The switch reveals a name
// picker (a label in front of the wildcard, the zone or the tailnet's name);
// the name is checked as you type, turning it on asks first and says exactly
// who can then reach the sign-in page, and the row shows the address with
// copy and open and the route's live state.
//
// Research it follows:
// - Cloudflare's "Published application" form (Subdomain + Domain select) and
//   Vercel's domain row (name, state pill, the fix under it): a label input
//   with the suffix beside it, validated before anything is saved.
// - Apple HIG "Toggles": a switch for a state that takes effect at once; here
//   it takes effect after the confirm, so it sits "on" only while the name is
//   being picked and snaps back on cancel.
// - Cloudflare One "Publish a self-hosted application" and "Protect with
//   Access": the confirm recommends an Access application in front.
// - Tailscale Serve docs: the machine's own name needs no Service; the
//   backend stays on loopback.
// - OWASP Session Management Cheat Sheet (host-only Secure cookies): a session
//   belongs to one address, so the dialog says you sign in again there.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Check, CircleCheck, Clock3, Copy, ExternalLink, Link2, Pencil, Power, RotateCw, ShieldAlert, TriangleAlert, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { ApiError } from "@/api/api";
import { sessionQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { copy, errorText } from "@/panel/ops";
import { exposuresKey } from "@/router/Tunnels";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { isCurrentHost, joinHost, kildApi, kildHostError, kildKeys, kildKindLabel, kildState, reachOf, splitHost, suffixesOf, type KildServe, type KildServing, type KildSetBody } from "./kild";
import { KIND_ICON } from "./PublisherChip";

/** The setting this section edits in place (the card's GroupMeta.covers). */
export const KILD_KEY = "net.publish.kild.hosts";

const TONE = { ok: "bg-live/12 text-live", wait: "bg-warning/14 text-warning", bad: "bg-danger/12 text-danger", off: "bg-tint/[0.06] text-fg-subtle" } as const;
const TONE_ICON: Record<keyof typeof TONE, LucideIcon | null> = { ok: CircleCheck, wait: Clock3, bad: TriangleAlert, off: null };

export function KildServeSection({ focused }: { focused?: boolean }) {
  const role = useQuery(sessionQuery).data?.user.role;
  const admin = role === "owner" || role === "admin";
  const poll = useSetting("ui.publishing.kild_poll");
  const q = useQuery({
    queryKey: kildKeys.all,
    queryFn: () => kildApi.get(),
    enabled: admin,
    staleTime: 15_000,
    retry: false,
    // While a name is still being published, read its state again so the pill turns Live by itself.
    refetchInterval: (query) => (poll && query.state.data?.items?.some((i) => i.state === "pending") ? poll : false),
  });
  if (!admin) return null; // who reaches the sign-in page is an admin's call; the API refuses others
  const items = q.data?.items ?? [];
  return (
    <section
      data-setting={KILD_KEY}
      aria-label="Also serve Kild through a tunnel"
      className={cn("flex flex-col gap-2 rounded-sm transition-shadow duration-500", focused && "shadow-[0_0_0_3px_color-mix(in_oklab,var(--color-accent),transparent_70%)]")}
    >
      <div>
        <p className="text-[13px] text-fg">Kild itself</p>
        <p className="text-xs text-pretty text-fg-subtle">Also serve this dashboard and its API through a tunnel, at a name you pick. Kild's own address keeps working.</p>
      </div>
      {q.isPending ? (
        <Skeleton className="h-9 w-full" />
      ) : q.error ? (
        <div className="flex min-h-9 items-center gap-3">
          <p className="flex-1 text-xs text-pretty text-fg-subtle">Couldn't load where Kild is served. {errorText(q.error)}</p>
          <Button size="xs" icon={RotateCw} onClick={() => q.refetch()}>
            Retry
          </Button>
        </div>
      ) : !items.length ? (
        <p className="flex min-h-9 items-center text-xs text-pretty text-fg-subtle">Set up Cloudflare Tunnel or Tailscale above first: Kild can then be served through it too.</p>
      ) : (
        items.map((k) => <KildRow key={k.via} k={k} refetch={() => void q.refetch()} />)
      )}
    </section>
  );
}

function KildRow({ k, refetch }: { k: KildServe; refetch(): void }) {
  const qc = useQueryClient();
  const spring = useSpring("gentle");
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  const debounce = useSetting("ui.publishing.kild_check_debounce");
  const defLabel = useSetting("ui.publishing.kild_label");
  const Icon = KIND_ICON[k.kind];
  const kind = kildKindLabel(k);
  const suffixes = suffixesOf(k);
  const on = !!k.host;

  // The name being picked: null while the row only shows what is saved.
  const [draft, setDraft] = useState<{ label: string; suffix: string } | null>(null);
  const editing = draft !== null;
  const startEdit = () => {
    const from = k.host || k.suggested || (suffixes[0] ? `${defLabel || "kild"}.${suffixes[0].suffix}` : "");
    const s = splitHost(from, suffixes);
    setDraft(s.suffix || !suffixes[0] ? s : { label: s.label, suffix: suffixes[0].suffix });
  };
  const host = draft ? joinHost(draft.label, draft.suffix) : k.host;
  const localErr = draft ? kildHostError(draft.label, draft.suffix, k.kind) : null;
  const changed = editing && host !== k.host;

  // Ask the server once typing pauses: the zone, depth and names already taken are its call.
  const [settled, setSettled] = useState("");
  useEffect(() => {
    if (!changed || localErr) return;
    const t = setTimeout(() => setSettled(host), debounce);
    return () => clearTimeout(t);
  }, [changed, localErr, host, debounce]);
  const asked = changed && !localErr && settled === host;
  const check = useQuery({
    queryKey: kildKeys.check(k.via, host),
    queryFn: () =>
      kildApi.set({ via: k.via, host, dryRun: true }).then(
        () => null,
        (e: unknown) => (e instanceof ApiError && e.detail ? e.detail : errorText(e)),
      ),
    enabled: asked,
    staleTime: 10_000,
    retry: false,
  });
  const serverErr = asked ? (check.data ?? null) : null;
  const checking = changed && !localErr && (!asked || check.isFetching);
  const err = localErr ?? serverErr;

  const put = (v: KildServing) => {
    qc.setQueryData(kildKeys.all, v);
    void qc.invalidateQueries({ queryKey: exposuresKey });
  };
  const apply = async (body: KildSetBody, done: string, note?: string) => {
    try {
      const r = await kildApi.set(body);
      put(r.serving);
      const links =
        r.publicUrlChange === "set"
          ? "Links in notifications and sign-in callbacks now use it (server.public_url)."
          : r.publicUrlChange === "reset"
            ? "server.public_url pointed at it and was reset: links use the address a request came to."
            : r.publicUrlChange === "locked"
              ? "server.public_url is set in instance.yaml or the environment, so it was not changed: update it there."
              : undefined;
      toast({ title: done, description: [note, links].filter(Boolean).join(" ") || undefined, tone: "success" });
      return true;
    } catch (e) {
      toast({ title: "Couldn't change where Kild is served", description: errorText(e), tone: "danger" });
      return false;
    }
  };

  const reach = reachOf(k);
  const turnOn = async () => {
    if (!draft || err || !changed) return;
    const ok = await confirm({
      title: on ? `Move Kild to ${host}?` : `Serve Kild at ${host}?`,
      body: (
        <span className="flex flex-col gap-2">
          <span>{reach.long}</span>
          <code className="block rounded-sm bg-bg/70 px-2.5 py-2 font-mono text-xs break-all text-fg">https://{host}</code>
          {k.kind === "cf" && (
            <span className="text-xs text-pretty text-fg-subtle">
              Recommended: in Cloudflare Zero Trust › Access › Applications add a self-hosted application for this name, and turn on Protect with Access on the tunnel's route, so only people you allow get as far as the sign-in page. Scripts and the kild CLI then need an Access service token.
            </span>
          )}
          <span className="text-xs text-pretty text-fg-subtle">
            {on ? `${k.host} stops answering. ` : ""}You sign in again at the new address (a session belongs to one address). Kild's own address keeps working.
          </span>
        </span>
      ),
      confirmLabel: on ? "Move Kild here" : "Serve Kild here",
      danger: reach.public,
    });
    if (!ok) return;
    if (await apply({ via: k.via, host, confirm: true }, `Kild is being published at ${host}`, "It answers once the pill turns Live.")) setDraft(null);
  };
  const turnOff = async () => {
    const here = isCurrentHost(k.host);
    const ok = await confirm({
      title: `Stop serving Kild at ${k.host}?`,
      body: (
        <span className="flex flex-col gap-2">
          <span>The name stops answering within a few seconds. Kild's own address keeps working, and you can turn this on again any time.</span>
          {here && <span className="text-danger">You are using this address right now: this page stops loading. Open Kild at its own address first.</span>}
          {k.isPublicUrl && <span className="text-xs text-fg-subtle">Links in notifications and sign-in callbacks use this address (server.public_url); it is reset, so they use the address a request came to.</span>}
        </span>
      ),
      confirmLabel: "Stop serving",
      danger: here,
    });
    if (ok && (await apply({ via: k.via, host: "" }, `Kild is no longer served at ${k.host}`))) setDraft(null);
  };
  const linksHere = async () => {
    const ok = await confirm({
      title: `Use ${k.host} in links?`,
      body: (
        <span className="flex flex-col gap-2">
          <span>Sets server.public_url to this address: links in notifications and emails, and sign-in (SSO) callbacks, then use it. Register the new callback address with your identity provider first.</span>
          <span className="text-xs text-pretty text-fg-subtle">
            A tunnel carries HTTPS only. TCP and UDP addresses and the S3 endpoint that follow server.public_url would point at a name that can't carry them: set ui.forms.domains.tcp_host and the S3 endpoint to this server's address if you use them.
          </span>
        </span>
      ),
      confirmLabel: "Use in links",
    });
    if (ok) await apply({ via: k.via, host: k.host, setPublicUrl: true }, `Links now use ${k.host}`);
  };

  const st = kildState(k);
  const StIcon = TONE_ICON[st.tone];
  const offWhy = !k.enabled && !on ? `${k.name} is disabled: enable it in Settings › Components first` : false;
  const menu = useContextMenu((): MenuEntry[] => [
    { kind: "item", label: "Copy address", icon: Copy, disabled: on ? false : "Kild isn't served through it yet", onSelect: () => void copy(k.url ?? `https://${k.host}`, "Address") },
    { kind: "item", label: "Open", icon: ExternalLink, disabled: !on ? "Kild isn't served through it yet" : k.state !== "ready" ? "Not live yet" : false, onSelect: () => window.open(k.url, "_blank", "noopener") },
    { kind: "item", label: "Check again", icon: RotateCw, onSelect: refetch },
    { kind: "separator" },
    { kind: "item", label: on ? "Change name…" : "Serve Kild here…", icon: Pencil, disabled: editing ? "Already picking a name" : offWhy, onSelect: startEdit },
    { kind: "item", label: "Use in links", icon: Link2, checked: k.isPublicUrl, disabled: !on ? "Turn it on first" : k.isPublicUrl ? "Links use it already (server.public_url)" : false, onSelect: () => void linksHere() },
    { kind: "separator" },
    { kind: "item", label: "Turn off", icon: Power, danger: true, disabled: on ? false : "It is off", onSelect: () => void turnOff() },
  ]);

  const pop = reduce ? { opacity: 0 } : { scale: 0.6, opacity: 0, filter: "blur(2px)" };
  const grow = { initial: { height: 0, opacity: 0 }, animate: { height: "auto", opacity: 1 }, exit: { height: 0, opacity: 0 }, transition: reduce ? { duration: 0 } : spring };
  const hint = err
    ? { text: err, tone: "text-danger" }
    : checking
      ? { text: "Checking the name…", tone: "text-fg-subtle" }
      : changed
        ? { text: `${host} can be used. ${suffixes.find((s) => s.suffix === draft?.suffix)?.note ?? ""}`.trim(), tone: "text-live" }
        : { text: k.kind === "ts" ? "This machine's own name needs no setup; any other name is a Tailscale Service (a tagged host, defined and approved)." : "A name in your zone. Under the wildcard it needs no DNS record of its own.", tone: "text-fg-subtle" };
  const saveWhy = !changed ? "Type a name first" : err ? "Fix the name first" : checking ? "Checking the name…" : false;

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a control on the row
    <div onContextMenu={menu} data-kild-via={k.via} data-state={k.state} className="flex flex-col rounded-[10px] bg-bg/40 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex h-9 items-center gap-2 pr-2.5 pl-2.5">
        <Icon size={14} strokeWidth={1.9} className="shrink-0 text-fg-muted" aria-hidden />
        <span className="min-w-0 flex-1 truncate text-xs text-fg">
          Also serve Kild through {kind}
          {k.name !== kind && <span className="text-fg-subtle"> · {k.name}</span>}
        </span>
        <AnimatePresence initial={false}>
          {on && (
            <motion.span key="pill" className="inline-flex shrink-0" initial={pop} animate={{ scale: 1, opacity: 1, filter: "blur(0px)" }} exit={pop} transition={bouncy}>
              <Tip content={k.message || (k.state === "ready" ? `Serving through ${k.name}. ${reach.short}.` : undefined)}>
                <span aria-live="polite" className={cn("inline-flex h-5 items-center overflow-hidden rounded-full px-1.5 text-2xs font-medium transition-[background-color,color] duration-200", TONE[st.tone])}>
                  <AnimatePresence initial={false} mode="popLayout">
                    <motion.span key={k.state} className="inline-flex items-center gap-1" initial={pop} animate={{ scale: 1, opacity: 1, filter: "blur(0px)" }} exit={pop} transition={bouncy}>
                      {k.state === "pending" ? <SpinnerFill size={10} /> : StIcon && <StIcon size={11} aria-hidden />}
                      {st.label}
                    </motion.span>
                  </AnimatePresence>
                </span>
              </Tip>
            </motion.span>
          )}
        </AnimatePresence>
        <Tip content={offWhy || undefined}>
          <span className="inline-flex">
            <Switch
              checked={on || editing}
              disabled={!!offWhy}
              aria-label={`Also serve Kild through ${kind} ${k.name}`}
              onCheckedChange={(v) => {
                if (v) startEdit();
                else if (on) void turnOff();
                else setDraft(null);
              }}
            />
          </span>
        </Tip>
      </div>

      <AnimatePresence initial={false}>
        {on && !editing && (
          <motion.div key="live" {...grow} className="overflow-hidden">
            <div className="flex flex-col gap-1 px-2.5 pb-2">
              <div className="flex h-7 items-center gap-1 rounded-xs bg-bg/60 pr-0.5 pl-2">
                <code className="min-w-0 flex-1 truncate font-mono text-xs text-fg" title={k.url}>
                  {k.url}
                </code>
                {k.isPublicUrl && (
                  <Tip content="Links in notifications and sign-in callbacks use this address (server.public_url). Change it in Settings › server.public_url.">
                    <span className="inline-flex h-5 shrink-0 items-center gap-1 rounded-full bg-tint/[0.06] px-1.5 text-2xs text-fg-subtle">
                      <Check size={10} aria-hidden />
                      Used in links
                    </span>
                  </Tip>
                )}
                <CopyButton text={k.url ?? ""} what="Address" />
                <IconButton label={k.state === "ready" ? "Open" : "Not live yet"} icon={ExternalLink} size="icon-sm" disabled={k.state !== "ready"} onClick={() => void window.open(k.url, "_blank", "noopener")} />
                <IconButton label="Change name" icon={Pencil} size="icon-sm" onClick={startEdit} />
              </div>
              <p className={cn("flex min-h-4 items-start gap-1 text-2xs text-pretty", k.state === "error" ? "text-danger" : k.state === "ready" ? "text-fg-subtle" : "text-warning")}>
                {reach.public && k.state === "ready" && <ShieldAlert size={11} className="mt-px shrink-0 text-warning" aria-hidden />}
                <span className="min-w-0">{k.state === "ready" ? `${reach.short}.${k.kind === "cf" ? " Put Cloudflare Access in front of it." : ""}` : k.message || "Waiting for the route."}</span>
              </p>
            </div>
          </motion.div>
        )}
        {draft && (
          <motion.div key="edit" {...grow} className="overflow-hidden">
            <div className="flex flex-col gap-1 px-2.5 pb-2">
              <div className="flex flex-wrap items-center gap-1.5">
                <Input
                  autoFocus
                  mono
                  aria-label={suffixes.length ? "Kild's name: the first label" : "Kild's name"}
                  aria-invalid={!!err || undefined}
                  spellCheck={false}
                  autoComplete="off"
                  value={draft.label}
                  placeholder={suffixes.length ? defLabel || "kild" : "kild.example.com"}
                  onChange={(e) => {
                    // A pasted or typed full name fills both parts (and picks the suffix it fits).
                    const raw = e.target.value.trim().toLowerCase();
                    const s = splitHost(raw, suffixes);
                    setDraft(s.suffix && !s.label.includes(".") ? s : { label: raw, suffix: draft.suffix });
                  }}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") void turnOn();
                    if (e.key === "Escape") {
                      e.stopPropagation();
                      setDraft(null);
                    }
                  }}
                  className={suffixes.length ? "w-36" : "w-72 max-w-full"}
                />
                {suffixes.length > 1 ? (
                  <Select<string>
                    aria-label="Under"
                    className="w-60 max-w-full"
                    value={draft.suffix}
                    onChange={(suffix) => setDraft({ label: draft.label, suffix })}
                    items={suffixes.map((s) => ({ value: s.suffix, label: `.${s.suffix}`, description: s.note }))}
                  />
                ) : (
                  suffixes[0] && <span className="min-w-0 truncate font-mono text-xs text-fg-muted">.{suffixes[0].suffix}</span>
                )}
                <span className="flex-1" />
                <Button size="xs" variant="ghost" onClick={() => setDraft(null)} title="Esc">
                  Cancel
                </Button>
                <Tip content={saveWhy || undefined}>
                  <Button size="xs" variant="primary" disabled={!!saveWhy} onClick={turnOn} title="Enter">
                    {on ? "Change name…" : "Serve Kild here…"}
                  </Button>
                </Tip>
              </div>
              {/* One line kept for the hint, the check and the error, so the row doesn't jump while typing. */}
              <p className={cn("flex min-h-4 items-start gap-1 text-2xs text-pretty transition-colors duration-150", hint.tone)} role={err ? "alert" : undefined} aria-live="polite">
                {checking && !err && <SpinnerFill size={10} className="mt-0.5 shrink-0" />}
                <span className="min-w-0">{hint.text}</span>
              </p>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
