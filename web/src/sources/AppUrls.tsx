// The addresses a GitHub App is given (D141): the Create GitHub App dialog,
// which picks the callback and webhook addresses before posting the manifest,
// and Update URLs for an existing App, which points its webhook here through
// GitHub's API and lists the URLs to paste on its settings page (the API
// can't change those).
//
// Research: GitHub, "Registering a GitHub App from a manifest" (callback_urls,
// hook_attributes) and REST "Update a webhook configuration for an app" (url
// and content_type only; no way to turn an inactive webhook on); Coolify's
// GitHub App flow ("Webhook endpoint": an instance address or a custom one,
// "such as a domain exposed through a tunnel"; base URL only, no path).
// Every URL is shown in full with its own copy button (NN/g: show exactly what
// will happen before a step that leaves the app).
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, ArrowRight, Check, ExternalLink, Globe, Laptop, Lock, Webhook } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useState, useSyncExternalStore, type ReactNode } from "react";
import { api } from "@/api/api";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { createGitHubApp } from "./actions";
import { sources } from "./api";
import { addressReach, sameAddress, withBrowser } from "./logic";
import type { AddressChoice, Addresses, GitHubApp, GitHubHookView, GitHubURLs } from "./types";

type Req = { id: number; kind: "create" } | { id: number; kind: "update"; app: GitHubApp };

let current: Req | null = null;
let seq = 0;
const listeners = new Set<() => void>();
const set = (r: Req | null) => {
  current = r;
  listeners.forEach((f) => f());
};

/** Opens Create GitHub App. */
export function openCreateApp() {
  set({ id: ++seq, kind: "create" });
}

/** Opens Update URLs for an existing App. */
export function openUpdateUrls(app: GitHubApp) {
  set({ id: ++seq, kind: "update", app });
}

export const appUrlsKey = (instanceId: string) => ["sources", "github", "urls", instanceId] as const;

/** Mounted once in the signed-in shell. */
export function GitHubUrlsHost() {
  const r = useSyncExternalStore(
    (f) => {
      listeners.add(f);
      return () => listeners.delete(f);
    },
    () => current,
  );
  // Keep the last request rendered while the dialog animates out.
  const [last, setLast] = useState(r);
  if (r && r !== last) setLast(r);
  const shown = r ?? last;
  if (!shown) return null;
  const close = () => set(null);
  return shown.kind === "create" ? (
    <CreateDialog key={shown.id} open={r === shown} close={close} />
  ) : (
    <UpdateDialog key={shown.id} app={shown.app} open={r === shown} close={close} />
  );
}

function useDebounced<T>(v: T, ms: number): T {
  const [d, setD] = useState(v);
  useEffect(() => {
    const t = setTimeout(() => setD(v), ms);
    return () => clearTimeout(t);
  }, [v, ms]);
  return d;
}

/** The two address fields: filled once from the settings' values (`defaults`, the first answer), then what is typed or picked. */
function useAddresses(defaults: Pick<GitHubURLs, "callbackBase" | "webhookBase"> | undefined) {
  const [cb, setCb] = useState<string | null>(null);
  const [wh, setWh] = useState<string | null>(null);
  if (defaults && cb === null) setCb(defaults.callbackBase);
  if (defaults && wh === null) setWh(defaults.webhookBase);
  const delay = useSetting("ui.sources.address_check_delay");
  const asked: Addresses = { callbackUrl: useDebounced(cb ?? "", delay).trim() || undefined, webhookUrl: useDebounced(wh ?? "", delay).trim() || undefined };
  return { cb: cb ?? "", wh: wh ?? "", setCb, setWh, asked };
}

/** Saves the chosen addresses as build.callback_url and build.webhook_url (instance settings). */
async function saveDefaults(a: Addresses, defaults: { callbackBase: string; webhookBase: string }) {
  const writes: Promise<unknown>[] = [];
  if (a.callbackUrl && !sameAddress(a.callbackUrl, defaults.callbackBase)) writes.push(api.setSetting("build.callback_url", a.callbackUrl.replace(/\/+$/, ""), { scope: "instance" }));
  if (a.webhookUrl && !sameAddress(a.webhookUrl, defaults.webhookBase)) writes.push(api.setSetting("build.webhook_url", a.webhookUrl.replace(/\/+$/, ""), { scope: "instance" }));
  await Promise.all(writes);
}

// GitHub only lets the owner of a private App install it, so this is asked before the App exists.
const WHO = {
  me: "Your own GitHub account and its repositories.",
  org: "The App belongs to this organization. You need to own it, or be one of its GitHub App managers.",
  any: "For several accounts and organizations. Others can install it too and then show up in your list, but they get no access to your repositories.",
} as const;

function CreateDialog({ open, close }: { open: boolean; close(): void }) {
  const [who, setWho] = useState<keyof typeof WHO>("me");
  const [login, setLogin] = useState("");
  const org = who === "org" ? login.trim() : undefined;
  const base = useQuery({ queryKey: ["sources", "github", "urls", "new"], queryFn: () => sources.urls(), retry: false });
  const f = useAddresses(base.data);
  const q = useQuery({ queryKey: ["sources", "github", "urls", "new", f.asked], queryFn: () => sources.urls(f.asked), enabled: !!base.data, retry: false, placeholderData: keepPreviousData });
  const [save, setSave] = useState(false);
  const rememberId = useId();
  const urls = q.data ?? base.data;
  const changed = !!base.data && (!sameAddress(f.cb, base.data.callbackBase) || !sameAddress(f.wh, base.data.webhookBase));
  const go = async () => {
    try {
      if (save && changed && base.data) await saveDefaults(f.asked, base.data);
    } catch (err) {
      toast({ tone: "danger", title: "Couldn't save the addresses as the defaults", description: errorText(err) });
      return;
    }
    close();
    await createGitHubApp(org, f.asked, who === "any");
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      size="lg"
      title="Create a GitHub App"
      description="Choose who can install it, where GitHub sends people back and where it delivers pushes. GitHub then asks you to confirm the App's name."
      footer={
        <>
          {changed && (
            <span className="mr-auto flex items-center gap-2 text-xs text-fg-muted">
              <Switch id={rememberId} checked={save} onCheckedChange={setSave} />
              <label htmlFor={rememberId}>Remember them (build.callback_url, build.webhook_url)</label>
            </span>
          )}
          <Button size="sm" variant="ghost" onClick={close}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" iconRight={ArrowRight} disabled={!urls || !!q.error || org === ""} onClick={go}>
            Continue on GitHub
          </Button>
        </>
      }
    >
      <div className="mb-4 flex flex-col gap-1.5">
        <h3 className="text-xs font-medium text-fg">Install it on</h3>
        <div className="flex items-center gap-3">
          <Segmented
            size="sm"
            aria-label="Who can install the App"
            value={who}
            onChange={setWho}
            items={[
              { value: "me", label: "My account" },
              { value: "org", label: "An organization" },
              { value: "any", label: "Any account" },
            ]}
          />
          <Input
            aria-label="Organization login"
            mono
            spellCheck={false}
            autoComplete="off"
            value={login}
            placeholder="acme"
            disabled={who !== "org"}
            onChange={(e) => setLogin(e.target.value.replace(/\s/g, ""))}
            className={cn("h-7 max-w-52 transition-opacity duration-150", who !== "org" && "invisible opacity-0")}
          />
        </div>
        <p className="min-h-8 text-xs text-pretty text-fg-subtle">{WHO[who]}</p>
      </div>
      <AddressFields f={f} urls={urls} loadError={base.error} />
      <Problem error={q.error} />
      {urls && (
        <Section title="GitHub will be given">
          <UrlRows
            rows={[
              { label: "Homepage", url: urls.homepageUrl },
              { label: "After creating", url: urls.redirectUrl, hint: "Redirect URL: GitHub hands Kild the App's keys here, once." },
              { label: "After installing", url: urls.setupUrl, hint: "Setup URL" },
              ...urls.callbackUrls.map((u, i) => ({ label: i ? "" : "Sign-in callback", url: u, hint: "GitHub sign-in and Connect GitHub" })),
              { label: "Webhook", url: urls.webhookUrl, empty: "None: GitHub can't reach the webhook address, so Kild checks for pushes every minute." },
            ]}
          />
          <BounceNote callback={urls.callbackBase} />
        </Section>
      )}
    </Dialog>
  );
}

function UpdateDialog({ app, open, close }: { app: GitHubApp; open: boolean; close(): void }) {
  const qc = useQueryClient();
  const base = useQuery({ queryKey: appUrlsKey(app.instanceId), queryFn: () => sources.appUrls(app.instanceId), retry: false, staleTime: 0 });
  const f = useAddresses(base.data?.want);
  const q = useQuery({
    queryKey: [...appUrlsKey(app.instanceId), f.asked],
    queryFn: () => sources.appUrls(app.instanceId, f.asked),
    enabled: !!base.data,
    retry: false,
    placeholderData: keepPreviousData,
  });
  const v = q.data ?? base.data;
  const changed = !!base.data && (!sameAddress(f.cb, base.data.want.callbackBase) || !sameAddress(f.wh, base.data.want.webhookBase));
  const put = (n: GitHubHookView) => {
    qc.setQueryData([...appUrlsKey(app.instanceId), f.asked], n);
    if (!changed) qc.setQueryData(appUrlsKey(app.instanceId), n);
  };
  const point = async () => {
    try {
      const n = await sources.updateAppUrls(app.instanceId, f.asked);
      put(n);
      toast({ tone: "success", title: "GitHub delivers webhooks here now", description: n.current.url });
    } catch (err) {
      toast({ tone: "danger", title: "Couldn't change the App's webhook", description: errorText(err) });
    }
  };
  const remember = async () => {
    try {
      if (base.data) await saveDefaults(f.asked, base.data.want);
      await qc.invalidateQueries({ queryKey: ["sources"] });
      toast({ tone: "success", title: "Saved as the defaults", description: "build.callback_url and build.webhook_url" });
    } catch (err) {
      toast({ tone: "danger", title: "Couldn't save the addresses", description: errorText(err) });
    }
  };
  const settingsUrl = v?.current.settingsUrl || app.settingsUrl;
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      size="lg"
      title={`Update the URLs of “${app.appName || app.slug || app.name}”`}
      description="Kild changes the webhook through GitHub's API. GitHub doesn't let apps change their other URLs, so paste those on the App's settings page."
      footer={
        <>
          {changed && (
            <Button size="sm" variant="ghost" className="mr-auto" onClick={remember}>
              Remember these addresses
            </Button>
          )}
          <Button size="sm" variant="primary" onClick={close}>
            Done
          </Button>
        </>
      }
    >
      <AddressFields f={f} urls={v?.want} loadError={base.error} />
      <Problem error={q.error} />
      {v && (
        <>
          <Section title="1 · Webhook" aside={<MatchBadge ok={!v.webhookDiffers && !!v.want.webhookUrl} />}>
            <UrlRows
              rows={[
                { label: "On GitHub now", url: v.current.url, empty: "No webhook URL" },
                { label: "Should be", url: v.want.webhookUrl, empty: "None: the webhook address isn't reachable from the internet, so Kild polls instead. Pick a public address above." },
              ]}
            />
            <div className="flex items-center gap-2 pt-1">
              <Button size="xs" variant={v.webhookDiffers ? "primary" : "secondary"} icon={Webhook} disabled={!v.want.webhookUrl || !v.webhookDiffers} onClick={point}>
                {v.webhookDiffers ? "Point the webhook here" : "Webhook points here"}
              </Button>
              <span className="text-2xs text-fg-subtle">GitHub keeps the webhook secret.</span>
            </div>
            {v.noEvents && v.want.webhookUrl && (
              <Note icon={AlertTriangle} tone="warning">
                This App was created without an active webhook, so GitHub sends nothing even with a URL. On its settings page, tick <b>Active</b> under Webhook, then under
                Permissions &amp; events subscribe to: {v.wantEvents.join(", ")}.
              </Note>
            )}
          </Section>
          <Section
            title="2 · Paste on GitHub"
            aside={
              <Button size="xs" variant="ghost" iconRight={ExternalLink} onClick={() => void window.open(settingsUrl, "_blank", "noopener,noreferrer")}>
                Open the App's settings
              </Button>
            }
          >
            <UrlRows
              rows={[
                { label: "Homepage URL", url: v.want.homepageUrl, warn: v.homepageDiffers ? `GitHub has ${v.current.homepageUrl || "none"}` : undefined },
                ...v.want.callbackUrls.map((u, i) => ({ label: i ? "" : "Callback URL", url: u, hint: "Under Identifying and authorizing users; add each one" })),
                { label: "Setup URL", url: v.want.setupUrl, hint: "Under Post installation" },
              ]}
            />
            <p className="text-2xs text-fg-subtle">GitHub's API can't read these, so Kild can't tell whether they already match.</p>
          </Section>
          <BounceNote callback={v.want.callbackBase} />
        </>
      )}
    </Dialog>
  );
}

function AddressFields({ f, urls, loadError }: { f: ReturnType<typeof useAddresses>; urls?: GitHubURLs; loadError: unknown }) {
  if (loadError)
    return (
      <Note icon={AlertTriangle} tone="danger">
        Couldn't read the addresses: {errorText(loadError)}
      </Note>
    );
  const choices = withBrowser(urls?.choices ?? [], typeof location === "undefined" ? "" : location.origin);
  return (
    <div className="grid grid-cols-2 gap-4">
      <AddressField
        label="Callback address"
        hint="GitHub sends you back here after creating, installing or signing in. It only has to open in your browser."
        value={f.cb}
        onChange={f.setCb}
        choices={choices}
        loading={!urls}
      />
      <AddressField
        label="Webhook address"
        hint="GitHub delivers pushes here, so it must be reachable from the internet."
        value={f.wh}
        onChange={f.setWh}
        choices={choices}
        loading={!urls}
        needsInternet
      />
    </div>
  );
}

const REACH = {
  internet: { icon: Globe, tip: "Reachable from the internet" },
  tailnet: { icon: Lock, tip: "Only on your tailnet: GitHub can't deliver webhooks there" },
  local: { icon: Laptop, tip: "A local address: GitHub can't deliver webhooks there" },
} as const;

function AddressField({
  label,
  hint,
  value,
  onChange,
  choices,
  loading,
  needsInternet,
}: {
  label: string;
  hint: string;
  value: string;
  onChange(v: string): void;
  choices: AddressChoice[];
  loading: boolean;
  needsInternet?: boolean;
}) {
  const id = useId();
  const spring = useSpring("snappy");
  const unreachable = needsInternet && !!value && addressReach(value) === "local";
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <label htmlFor={id} className="text-xs font-medium text-fg">
        {label}
      </label>
      <Input
        id={id}
        mono
        spellCheck={false}
        autoComplete="off"
        disabled={loading}
        placeholder={loading ? "Reading…" : "https://kild.example.com"}
        value={value}
        onChange={(e) => onChange(e.target.value.trim())}
      />
      <div className="flex min-h-6 flex-wrap gap-1">
        {choices.map((c) => {
          const R = REACH[c.reach];
          const on = sameAddress(value, c.url);
          const bad = needsInternet && c.reach !== "internet";
          return (
            <Tip key={c.url} content={`${c.url} · ${R.tip}`}>
              <motion.button
                type="button"
                whileTap={{ scale: 0.95 }}
                transition={spring}
                aria-pressed={on}
                onClick={() => onChange(c.url)}
                className={cn(
                  "inline-flex h-6 max-w-full items-center gap-1 rounded-full px-2 text-[11px] transition-[background-color,color,box-shadow] duration-150 ease-out",
                  on ? "bg-accent/15 text-accent shadow-[0_0_0_1px_var(--color-accent)]" : "bg-tint/[0.05] text-fg-muted hover:bg-tint/[0.09] hover:text-fg",
                  bad && !on && "text-fg-subtle",
                )}
              >
                {on ? <Check size={11} aria-hidden /> : <R.icon size={11} aria-hidden />}
                <span className="truncate">{c.label}</span>
              </motion.button>
            </Tip>
          );
        })}
      </div>
      <p className={cn("text-2xs text-pretty", unreachable ? "text-warning" : "text-fg-subtle")}>
        {unreachable ? "A local address: GitHub can't deliver webhooks there, so Kild will check for pushes every minute instead." : hint}
      </p>
    </div>
  );
}

function Section({ title, aside, children }: { title: string; aside?: ReactNode; children: ReactNode }) {
  return (
    <section className="mt-4 flex flex-col gap-1.5">
      <div className="flex h-6 items-center gap-2">
        <h3 className="flex-1 text-xs font-medium text-fg">{title}</h3>
        {aside}
      </div>
      {children}
    </section>
  );
}

function MatchBadge({ ok }: { ok: boolean }) {
  const spring = useSpring("bouncy");
  return (
    <AnimatePresence mode="popLayout" initial={false}>
      <motion.span
        key={String(ok)}
        initial={{ opacity: 0, scale: 0.8 }}
        animate={{ opacity: 1, scale: 1 }}
        exit={{ opacity: 0, scale: 0.8 }}
        transition={spring}
        className={cn("rounded-full px-1.5 text-[10px] leading-4", ok ? "bg-live/12 text-live" : "bg-warning/15 text-warning")}
      >
        {ok ? "matches" : "differs"}
      </motion.span>
    </AnimatePresence>
  );
}

interface Row {
  label: string;
  url: string;
  hint?: string;
  empty?: string;
  warn?: string;
}

/** Label, the whole URL (wrapping, never cut) and a copy button; fixed row height per line, so nothing jumps while the values change. */
function UrlRows({ rows }: { rows: Row[] }) {
  return (
    <ul className="flex flex-col overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]">
      {rows.map((r, i) => (
        <li key={`${r.label}-${i}`} className={cn("flex min-h-9 items-center gap-3 px-3 py-1.5 text-xs", i > 0 && "border-t border-line")}>
          <span className="w-28 shrink-0 text-fg-muted">
            {r.hint && r.label ? (
              <Tip content={r.hint}>
                <span className="cursor-help">{r.label}</span>
              </Tip>
            ) : (
              r.label
            )}
          </span>
          {r.url ? (
            <span className="min-w-0 flex-1 font-mono text-[11px] break-all text-fg">{r.url}</span>
          ) : (
            <span className="min-w-0 flex-1 text-fg-subtle">{r.empty}</span>
          )}
          {r.warn && (
            <Tip content={r.warn}>
              <span className="rounded-full bg-warning/15 px-1.5 text-[10px] leading-4 text-warning">differs</span>
            </Tip>
          )}
          {r.url && <CopyButton text={r.url} what={(r.label || "callback URL").toLowerCase()} />}
        </li>
      ))}
    </ul>
  );
}

function Note({ icon: Icon, tone, children }: { icon: typeof AlertTriangle; tone: "warning" | "danger" | "muted"; children: ReactNode }) {
  return (
    <p className={cn("mt-2 flex gap-2 text-xs text-pretty", tone === "warning" ? "text-warning" : tone === "danger" ? "text-danger" : "text-fg-subtle")}>
      <Icon size={13} aria-hidden className="mt-px shrink-0" />
      <span>{children}</span>
    </p>
  );
}

function Problem({ error }: { error: unknown }) {
  return error ? (
    <Note icon={AlertTriangle} tone="danger">
      {errorText(error)}
    </Note>
  ) : null;
}

/** When GitHub comes back at another address than this tab's, say what happens there. */
function BounceNote({ callback }: { callback: string }) {
  let host = "";
  try {
    host = new URL(callback).host;
  } catch {
    return null;
  }
  if (typeof location === "undefined" || host === location.host) return null;
  return (
    <Note icon={ArrowRight} tone="muted">
      GitHub brings you back at {host}. Creating the App finishes here either way (Kild sends that step on to {location.host}, where you're signed in); after
      installing it, sign in at {host} if you aren't, or come back to this tab.
    </Note>
  );
}
