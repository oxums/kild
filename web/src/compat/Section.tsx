// "Connection string" in a store's or queue's Settings: the two switches
// (staged like every setting), the string itself, masked, with copy and an
// eye that hides it again by itself, its other variables, the keys, code for
// each client and what Kild answers. Before the deploy that turns it on, the
// same rows stand where the values will be, so nothing moves when they come.
import { AlertTriangle, Cable, Eye, EyeOff, FileText, Globe, Link2, Lock, Plus, ShieldAlert, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useState, type ReactNode } from "react";
import { useResource } from "@/api/queries";
import type { CompatView } from "@/gen/api/types.gen";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton, copyText } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { SettingLink, SettingText } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Field, Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { compatApi, notDeployed, revealMs, useCompat } from "./api";
import { Keys } from "./Keys";
import { addressProblem, configOf, envFile, isSecretVar, sectionState, sqsName, valuesFor, VARS, type CompatKind } from "./logic";
import { copyString, setAddresses, setFifo, setPublic, turnOff, turnOn } from "./ops";
import { Snippets } from "./Snippet";
import { SupportedList } from "./Supported";
import { CompatTraffic } from "./Traffic";

const about = {
  kv: "Redis clients (ioredis, redis-py, go-redis, redis-cli) use this store with one URL.",
  queue: "SQS clients (AWS SDKs, Celery, the aws CLI) use this queue with a URL and a key pair.",
} as const;

export function CompatSection({ envId, id, kind }: { envId: string; id: string; kind: CompatKind }) {
  const r = useResource(envId, id);
  const q = useCompat(envId, id);
  const spring = useSpring("snappy");
  const ids = useId();
  const v = q.data;
  const cfg = configOf(r?.config);
  const { phase, staged } = sectionState(cfg, v);
  const menu = useContextMenu((): MenuEntry[] => [
    cfg.enabled
      ? { kind: "item", label: "Copy connection string", icon: Link2, disabled: v?.enabled ? false : "Deploy first: its key is made then", onSelect: () => void copyString(envId, id) }
      : { kind: "item", label: "Turn on", icon: Cable, disabled: v?.blocked ? "An admin turned connection strings off" : false, onSelect: () => void turnOn(envId, id) },
    { kind: "item", label: cfg.public ? "Close to the outside" : "Reachable from outside…", icon: cfg.public ? Lock : Globe, disabled: cfg.enabled ? false : "Turn it on first", onSelect: () => void setPublic(envId, id, !cfg.public) },
    { kind: "separator" },
    { kind: "item", label: "Turn off…", danger: true, disabled: cfg.enabled ? false : "Already off", onSelect: () => void turnOff(envId, id) },
  ]);
  if (!r) return null;
  const blocked = !!v?.blocked;

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: every entry is also a control in the section
    <section aria-label="Connection string" className="flex flex-col gap-3 rounded-lg bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)]" onContextMenu={menu}>
      <Setting
        id={`${ids}-on`}
        title="Connection string"
        hint={about[kind]}
        icon={
          <span className={cn("mt-0.5 grid size-7 shrink-0 place-items-center rounded-full transition-colors", cfg.enabled ? "bg-live/15 text-live" : "bg-surface-3 text-fg-subtle")}>
            <Cable size={14} aria-hidden />
          </span>
        }
        checked={cfg.enabled}
        disabled={blocked && !cfg.enabled}
        onChange={(on) => void (on ? turnOn(envId, id) : turnOff(envId, id))}
      />
      {blocked && (
        <Callout icon={ShieldAlert} tone="warning">
          <Blocked text={v!.blocked!} setting={v!.setting} />
        </Callout>
      )}
      {v?.problem && (
        <Callout icon={AlertTriangle} tone="danger">
          <SettingText text={v.problem} />
        </Callout>
      )}
      {q.isError && !notDeployed(q.error) && (
        <Callout icon={AlertTriangle} tone="danger">
          Couldn't read the connection string. {errorText(q.error)}{" "}
          <button type="button" className="font-medium text-fg underline underline-offset-2" onClick={() => void q.refetch()}>
            Try again
          </button>
        </Callout>
      )}

      <AnimatePresence initial={false}>
        {phase !== "off" && (
          <motion.div key="on" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-1 overflow-hidden px-1">
            <div className="flex flex-col gap-4 border-t border-line pt-3 pb-0.5">
              {/* A new key or address is another string: whatever was revealed goes. */}
              <StringBox key={`${v?.enabled}-${v?.public}-${v?.fifo}-${v?.keys.find((k) => k.primary)?.id}`} kind={kind} id={id} v={v} />
              {cfg.enabled && <Access envId={envId} id={id} kind={kind} blocked={blocked} />}
              {v?.enabled && <Keys envId={envId} v={v} />}
              <Snippets kind={kind} isPublic={!!v?.enabled && v.public} fifo={cfg.fifo} queue={sqsName(v?.variables.find((x) => x.name === "SQS_QUEUE_URL")?.value) ?? r.name} />
              {!!v?.supported.length && <SupportedList kind={kind} list={v.supported} />}
              {kind === "kv" && v?.enabled && (
                <div className="flex flex-col gap-2">
                  <h4 className="text-xs font-medium text-fg-muted">Traffic</h4>
                  <CompatTraffic kind="kv" id={id} />
                </div>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      {/* Always there, so it is announced; empty it takes no room, not even the gap above it. */}
      <div aria-live="polite" className="-mt-3">
        <AnimatePresence initial={false}>
          {staged && (
            <motion.p key="staged" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden text-2xs text-pretty text-staged">
              <span className="block pt-2">{staged}</span>
            </motion.p>
          )}
        </AnimatePresence>
      </div>
    </section>
  );
}

function Setting({ id, title, hint, icon, checked, disabled, onChange }: { id: string; title: string; hint: string; icon?: ReactNode; checked: boolean; disabled?: boolean; onChange(on: boolean): void }) {
  return (
    <div className="flex items-start gap-3">
      {icon}
      <div className="min-w-0 flex-1">
        <label htmlFor={id} className="text-[13px] font-medium text-fg">
          {title}
        </label>
        <p className="text-2xs text-pretty text-fg-subtle">{hint}</p>
      </div>
      <Switch id={id} aria-label={title} checked={checked} disabled={disabled} onCheckedChange={onChange} />
    </div>
  );
}

function Callout({ icon: Icon, tone, children }: { icon: typeof Lock; tone: "warning" | "danger"; children: ReactNode }) {
  return (
    <p role="alert" className={cn("flex items-start gap-2 rounded-md p-2 text-2xs text-pretty text-fg-muted", tone === "danger" ? "bg-danger/10" : "bg-warning/10")}>
      <Icon size={14} className={cn("mt-px shrink-0", tone === "danger" ? "text-danger" : "text-warning")} aria-hidden />
      <span className="min-w-0 flex-1 break-words">{children}</span>
    </p>
  );
}

/** The server's reason, with the setting it names as a link. */
function Blocked({ text, setting }: { text: string; setting: string }) {
  const [before = "", ...rest] = text.split(setting);
  return (
    <>
      {before.charAt(0).toUpperCase() + before.slice(1)}
      <SettingLink k={setting} />
      {rest.join(setting)}
    </>
  );
}

// ---------------------------------------------------------------- the string

function StringBox({ kind, id, v }: { kind: CompatKind; id: string; v: CompatView | undefined }) {
  const [outside, setOutside] = useState(false);
  const [secrets, setSecrets] = useState<Record<string, string> | null>(null);
  const ready = !!v?.enabled;
  const isPublic = ready && v.public;
  const out = outside && isPublic;

  // Hides again by itself, so a key is not left on a shared screen.
  useEffect(() => {
    const ms = revealMs();
    if (!secrets || ms <= 0) return;
    const t = setTimeout(() => setSecrets(null), ms);
    return () => clearTimeout(t);
  }, [secrets]);

  const masked = Object.fromEntries((v?.variables ?? []).map((x) => [x.name, x.value]));
  const about = Object.fromEntries((v?.variables ?? []).map((x) => [x.name, x.about]));
  const shown = valuesFor(kind, ready ? (secrets ?? masked) : {}, out);
  const [main = "", ...others] = VARS[kind];
  const read = () => compatApi.reveal(id).then((s) => valuesFor(kind, s.values, out));
  /** Secrets are read inside the click and copied without being shown. */
  const text = (name: string) => (isSecretVar(name) ? () => read().then((x) => x[name] ?? "") : (shown[name] ?? ""));
  const toggle = async () => {
    if (secrets) return setSecrets(null);
    try {
      setSecrets((await compatApi.reveal(id)).values);
    } catch (e) {
      toast({ title: "Couldn't reveal the key", description: errorText(e), tone: "danger" });
    }
  };

  return (
    <div className="flex flex-col rounded-md bg-canvas px-2.5 py-1.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <div className="flex h-9 items-center gap-1">
        <Value name={main} value={shown[main]} revealed={!!secrets} empty="It shows here once you deploy: its first key is made then." className="text-xs text-fg" />
        <IconButton label={secrets ? "Hide the key" : "Reveal the key"} aria-pressed={!!secrets} icon={secrets ? EyeOff : Eye} size="icon-sm" className="size-6" disabled={!ready} onClick={toggle} />
        {ready ? <CopyButton text={text(main)} what={main} /> : <span className="size-6 shrink-0" />}
      </div>
      <ul>
        {others.map((n) => (
          <li key={n} className="flex h-7 items-center gap-1 border-t border-line/60" title={about[n]}>
            <span className="w-44 shrink-0 truncate font-mono text-[11px] text-fg-subtle">{n}</span>
            <Value name={n} value={shown[n]} revealed={!!secrets} empty="after the deploy" className="text-[11px] text-fg-muted" />
            {ready ? <CopyButton text={text(n)} what={n} /> : <span className="size-6 shrink-0" />}
          </li>
        ))}
      </ul>
      <div className="flex h-9 items-center gap-2 border-t border-line/60">
        {isPublic ? (
          <Segmented<"in" | "out">
            size="sm"
            aria-label="Which address"
            value={out ? "out" : "in"}
            onChange={(x) => setOutside(x === "out")}
            items={[
              { value: "in", label: "Private", icon: Lock },
              { value: "out", label: "Outside", icon: Globe },
            ]}
          />
        ) : (
          <span className="flex min-w-0 items-center gap-1.5 truncate text-2xs text-fg-subtle">
            <Lock size={12} aria-hidden /> Reachable from this environment only
          </span>
        )}
        <span className="flex-1" />
        <Button size="xs" variant="ghost" icon={FileText} disabled={!ready} onClick={() => copyEnv(read)}>
          Copy as .env
        </Button>
      </div>
    </div>
  );
}

async function copyEnv(read: () => Promise<Record<string, string>>) {
  if (await copyText(() => read().then(envFile), "the variables")) toast({ title: "Copied the variables as .env lines", description: "They hold the key: keep them secret.", tone: "success", duration: 2500 });
}

/** One value on one line, masked or not: it scrolls sideways and never grows the row. */
function Value({ name, value, revealed, empty, className }: { name: string; value: string | undefined; revealed: boolean; empty: string; className: string }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  if (!value) return <span className="min-w-0 flex-1 truncate text-2xs text-fg-subtle">{empty}</span>;
  return (
    <span className="grid min-w-0 flex-1 overflow-x-auto [scrollbar-width:none]">
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={revealed && isSecretVar(name) ? "shown" : value}
          aria-label={name}
          className={cn("font-mono whitespace-nowrap select-all [grid-area:1/1]", className)}
          initial={{ opacity: 0, filter: reduce ? "none" : "blur(3px)" }}
          animate={{ opacity: 1, filter: "blur(0px)" }}
          exit={{ opacity: 0, transition: { duration: 0.08 } }}
          transition={spring}
        >
          {value}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

// ---------------------------------------------------------------- who gets in

function Access({ envId, id, kind, blocked }: { envId: string; id: string; kind: CompatKind; blocked: boolean }) {
  const cfg = configOf(useResource(envId, id)?.config);
  const spring = useSpring("snappy");
  const ids = useId();
  const [address, setAddress] = useState("");
  const problem = address.trim() ? addressProblem(address, cfg.addresses) : undefined;
  const add = async () => {
    if (!address.trim() || problem) return;
    if (await setAddresses(envId, id, [...cfg.addresses, address.trim()])) setAddress("");
  };
  return (
    <div className="flex flex-col gap-3">
      <Setting
        id={`${ids}-public`}
        title="Reachable from outside"
        hint={`Also over TLS from the internet. ${kind === "kv" ? "Redis" : "SQS"} clients can't sign in with a browser, so a key is always the way in, and allowed addresses can narrow it.`}
        checked={cfg.public}
        disabled={blocked && !cfg.public}
        onChange={(on) => void setPublic(envId, id, on)}
      />
      <AnimatePresence initial={false}>
        {cfg.public && (
          <motion.div key="addresses" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-m-1 overflow-hidden p-1">
            <div className="flex flex-col gap-1.5">
              <span className="text-xs font-medium text-fg-muted">Allowed addresses</span>
              <ul className="flex min-h-7 flex-wrap items-center gap-1.5" aria-label="Allowed addresses">
                <AnimatePresence initial={false} mode="popLayout">
                  {!cfg.addresses.length && (
                    <motion.li key="any" layout initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={spring} className="text-2xs text-fg-subtle">
                      Any address with a key. Add one to let in only those.
                    </motion.li>
                  )}
                  {cfg.addresses.map((a) => (
                    <motion.li
                      key={a}
                      layout
                      initial={{ opacity: 0, scale: 0.9 }}
                      animate={{ opacity: 1, scale: 1 }}
                      exit={{ opacity: 0, scale: 0.9 }}
                      transition={spring}
                      className="inline-flex h-7 items-center gap-1 rounded-full bg-surface-2 pr-1 pl-2.5 font-mono text-2xs text-fg shadow-[0_0_0_1px_var(--color-line)]"
                    >
                      {a}
                      <IconButton label={`Remove ${a}`} icon={X} size="icon-sm" className="size-5 rounded-full" onClick={() => setAddresses(envId, id, cfg.addresses.filter((x) => x !== a))} />
                    </motion.li>
                  ))}
                </AnimatePresence>
              </ul>
              <div className="flex items-start gap-2">
                <Field className="flex-1" error={problem}>
                  <Input
                    aria-label="Add an allowed address"
                    mono
                    spellCheck={false}
                    autoComplete="off"
                    placeholder="203.0.113.7 or 203.0.113.0/24"
                    value={address}
                    aria-invalid={!!problem}
                    onChange={(e) => setAddress(e.target.value)}
                    onKeyDown={(e) => e.key === "Enter" && void add()}
                  />
                </Field>
                <Button icon={Plus} disabled={!address.trim() || !!problem} onClick={add}>
                  Add
                </Button>
              </div>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
      {kind === "queue" && (
        <Setting
          id={`${ids}-fifo`}
          title="FIFO queue"
          hint="Its SQS name ends in .fifo, and every message needs a MessageGroupId: one group stays in order."
          checked={cfg.fifo}
          onChange={(on) => void setFifo(envId, id, on)}
        />
      )}
    </div>
  );
}
