// The body of an access policy, shared by a service's Access tab and the
// defaults in Settings: ways in as cards that combine (Cloudflare Access login
// methods, Vercel's protection methods), then scope (domains, paths) and
// bypass paths with suggestion chips, then the session length. Method and
// scope stay separate, as Vercel keeps "how" apart from "what". A way in this
// instance can't offer stays visible, disabled, with the reason and the exact
// fix (setting keys are links).
import { AtSign, Bot, Fingerprint, Globe, KeyRound, Mail, Network, Plus, UserRound } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, type ReactNode } from "react";
import type { LucideIcon } from "lucide-react";
import { StringList } from "@/forms/widgets/StringList";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { SettingText } from "@/settings/SettingLink";
import { openContextMenu } from "@/ui/context-menu";
import { Field } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { usePresetSetting, type AccessPolicy, type AccessReady } from "./api";
import {
  addOnce,
  allowOf,
  freshSuggestions,
  methodBlocked,
  methodOn,
  policyErrors,
  DEFAULT_SESSIONS,
  sessionLabel,
  setAddresses,
  setAllow,
  setList,
  setMethod,
  type AllowKey,
  type MethodKey,
  durationWords,
} from "./logic";

const CARDS: { key: MethodKey; icon: LucideIcon; title: string; body: string; allow?: { placeholder: string; hint: string } }[] = [
  { key: "kild", icon: UserRound, title: "Kild account", body: "Members of this project sign in with their Kild account.", allow: { placeholder: "Add an email or @domain…", hint: "Empty: every member of the project." } },
  { key: "sso", icon: Fingerprint, title: "Single sign-on", body: "Anyone your identity provider signs in, member or not.", allow: { placeholder: "Add an email or @domain…", hint: "Empty: anyone the provider signs in." } },
  { key: "email", icon: Mail, title: "Emailed code", body: "A one-time code sent to an allowed address.", allow: { placeholder: "Add an email, @domain or *…", hint: "Required. * lets anyone with an inbox in." } },
  { key: "password", icon: KeyRound, title: "Password", body: "One shared password, typed once per browser." },
  { key: "tailscale", icon: Network, title: "Tailnet", body: "People on your tailnet, through a Tailscale exposure.", allow: { placeholder: "Add a login or @domain…", hint: "Empty: everyone on the tailnet." } },
  { key: "addresses", icon: Globe, title: "Addresses", body: "Requests from these addresses get in without signing in." },
  { key: "tokens", icon: Bot, title: "Machine tokens", body: "Programs send Authorization: Bearer <token>." },
];

export function PolicyEditor({
  value,
  onChange,
  ready,
  suggest,
  hosts,
  readOnly,
  extras,
  defaultSession,
  tcp,
}: {
  value: AccessPolicy;
  onChange(p: AccessPolicy): void;
  ready?: AccessReady;
  /** Bypass paths worth adding (health checks, webhooks). */
  suggest?: string[] | null;
  /** The service's domains, offered as scope chips. */
  hosts?: string[];
  readOnly?: string | false;
  /** Per-method controls under a card that is on (the service's password and tokens). */
  extras?: Partial<Record<MethodKey, ReactNode>>;
  /** access.session.max_age, in seconds. */
  defaultSession: number;
  /** A database's policy guards its ports' HTTP addresses, which have no domains or paths to choose from. */
  tcp?: boolean;
}) {
  const errors = policyErrors(value);
  const ro = !!readOnly;
  const session = value.sessionSeconds ?? 0;
  const presets = usePresetSetting("ui.access.session_presets", DEFAULT_SESSIONS, true).map((p) => p.seconds);
  // A length set elsewhere (the IaC file) that no preset matches still shows, selected.
  const sessions = presets.includes(session) ? presets : [...presets, session];
  const bypassChips = freshSuggestions(suggest, value.bypass);
  const hostChips = freshSuggestions(hosts, value.hosts);

  return (
    <div className="flex flex-col gap-5">
      <section aria-labelledby="ways-h" className="flex flex-col gap-2">
        <header>
          <h3 id="ways-h" className="text-sm font-semibold">
            Ways in
          </h3>
          <p className={cn("text-xs", errors.methods ? "text-danger" : "text-fg-muted")}>{errors.methods ?? "Turn on as many as you like: any one of them lets a visitor in."}</p>
        </header>
        <div className="flex flex-col gap-1.5">
          {CARDS.map((c) => (
            <MethodCard
              key={c.key}
              card={tcp && c.key === "tokens" ? { ...c, body: "Programs start kild-tcp with KILD_TCP_TOKEN=<token>." } : c}
              policy={value}
              onChange={onChange}
              blocked={methodBlocked(c.key, ready)}
              readOnly={readOnly}
              error={errors[c.key]}
              ready={ready}
              extra={extras?.[c.key]}
            />
          ))}
        </div>
      </section>

      {!tcp && (
        <section aria-labelledby="scope-h" className="flex flex-col gap-3">
          <header>
            <h3 id="scope-h" className="text-sm font-semibold">
              Where it asks
            </h3>
            <p className="text-xs text-fg-muted">Leave both empty to protect every domain and path.</p>
          </header>
          <ListField label="Only these domains" hint="Empty: all of the service's domains." error={errors.hosts} placeholder="Add a domain…" value={value.hosts} chips={hostChips} readOnly={ro} onChange={(l) => onChange(setList(value, "hosts", l))} />
          <ListField label="Only these paths" hint="/exact, /prefix/ or /prefix/*. Empty: every path." error={errors.paths} placeholder="/admin/*" value={value.paths} readOnly={ro} onChange={(l) => onChange(setList(value, "paths", l))} />
          <ListField
            label="Never ask on"
            hint="Health checks and webhooks that can't sign in. Matched on the path as the router normalises it."
            error={errors.bypass}
            placeholder="/healthz"
            value={value.bypass}
            chips={bypassChips}
            readOnly={ro}
            onChange={(l) => onChange(setList(value, "bypass", l))}
          />
        </section>
      )}

      <section aria-labelledby="session-h" className="flex flex-col gap-2">
        <header>
          <h3 id="session-h" className="text-sm font-semibold">
            Session length
          </h3>
          <p className="text-xs text-fg-muted">
            How long a sign-in lasts. Default follows <SettingText text="access.session.max_age" /> ({durationWords(defaultSession)}).
          </p>
        </header>
        <Segmented
          size="sm"
          aria-label="Session length"
          value={String(session)}
          onChange={(v) => !ro && onChange({ ...value, sessionSeconds: Number(v) || undefined })}
          items={sessions.map((s) => ({ value: String(s), label: sessionLabel(s), disabled: ro ? (readOnly as string) : undefined }))}
        />
      </section>
    </div>
  );
}

function MethodCard({
  card,
  policy,
  onChange,
  blocked,
  readOnly,
  error,
  ready,
  extra,
}: {
  card: (typeof CARDS)[number];
  policy: AccessPolicy;
  onChange(p: AccessPolicy): void;
  blocked: string | false;
  readOnly?: string | false;
  error?: string;
  ready?: AccessReady;
  extra?: ReactNode;
}) {
  const on = methodOn(policy, card.key);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const id = useId();
  // A way in that is on but can't work here stays switchable off; one that is off can't be turned on.
  const disabled = readOnly || (!on && blocked);
  const Icon = card.icon;
  const toggle = (v: boolean) => !disabled && onChange(setMethod(policy, card.key, v));
  const allowKey = card.allow ? (card.key as AllowKey) : null;
  const menu: MenuEntry[] = [
    { kind: "item", label: on ? `Turn off ${card.title}` : `Turn on ${card.title}`, disabled: on ? readOnly || false : disabled || false, onSelect: () => toggle(!on) },
    ...(allowKey && on
      ? ([
          { kind: "separator" },
          { kind: "item", label: "Allow anyone (*)", icon: AtSign, disabled: readOnly || false, onSelect: () => onChange(setAllow(policy, allowKey, ["*"])) },
          { kind: "item", label: "Clear the list", disabled: readOnly || (allowOf(policy, allowKey).length ? false : "Already empty"), onSelect: () => onChange(setAllow(policy, allowKey, [])) },
        ] as MenuEntry[])
      : []),
  ];

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the context menu repeats the switch
    <div
      onContextMenu={(e) => openContextMenu(e, menu)}
      className={cn(
        "rounded-[12px] bg-surface-2 shadow-[0_0_0_1px_var(--color-line)] transition-[box-shadow,background-color] duration-200 ease-out",
        on && "bg-[color-mix(in_oklab,var(--color-surface-2),var(--color-accent)_4%)] shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_35%,var(--color-line))]",
        error && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_60%,transparent)]",
      )}
    >
      {/* The whole row toggles, like a macOS settings row; the switch is the keyboard control. */}
      {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-static-element-interactions -- the switch inside handles the keyboard */}
      <div
        onClick={(e) => !(e.target as HTMLElement).closest("[role=switch]") && toggle(!on)}
        className={cn("flex items-center gap-2.5 px-3 py-2.5 select-none", disabled ? "cursor-not-allowed" : "cursor-pointer")}
      >
        <span className={cn("grid size-7 shrink-0 place-items-center rounded-md transition-colors duration-200", on ? "bg-accent/15 text-accent" : "bg-surface-3 text-fg-muted", !on && blocked && "opacity-50")}>
          <Icon size={14} strokeWidth={1.75} />
        </span>
        <span className="flex min-w-0 flex-1 flex-col">
          <span className={cn("text-[13px] font-medium", !on && blocked ? "text-fg-subtle" : "text-fg")}>{card.title}</span>
          <span className="text-2xs leading-4 text-pretty text-fg-subtle">{card.body}</span>
        </span>
        <Switch checked={on} disabled={!!disabled} onCheckedChange={toggle} aria-label={card.title} />
      </div>
      {blocked && (
        <p className={cn("-mt-1 px-3 pb-2.5 pl-[50px] text-2xs leading-4 text-pretty", on ? "text-warning" : "text-fg-subtle")}>
          <SettingText text={on ? `On, but it can't work yet. ${blocked}` : blocked} />
        </p>
      )}
      <AnimatePresence initial={false}>
        {on && (card.allow || card.key === "addresses" || extra) && (
          <motion.div
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0, transition: { duration: 0.15 } }}
            transition={spring}
            className="overflow-hidden"
          >
            <motion.div initial={{ y: reduce ? 0 : -4 }} animate={{ y: 0 }} transition={spring} className="flex flex-col gap-2 px-3 pt-0.5 pb-3 pl-[50px]">
              {card.key === "sso" && (ready?.sso?.length ?? 0) > 1 && (
                <Select
                  aria-label="Provider"
                  value={policy.methods.sso?.provider ?? ""}
                  disabled={!!readOnly}
                  onChange={(v) => onChange({ ...policy, methods: { ...policy.methods, sso: { ...policy.methods.sso, provider: v || undefined } } })}
                  items={[{ value: "", label: "Any enabled provider" }, ...(ready?.sso ?? []).map((p) => ({ value: p.id, label: p.name }))]}
                />
              )}
              {allowKey && (
                <Field hint={card.allow!.hint} error={error}>
                  <StringList id={`${id}-allow`} value={allowOf(policy, allowKey)} placeholder={card.allow!.placeholder} disabled={!!readOnly} invalid={!!error} onChange={(l) => onChange(setAllow(policy, allowKey, l ?? []))} />
                </Field>
              )}
              {card.key === "addresses" && (
                <Field hint="Addresses or CIDRs, e.g. 203.0.113.0/24 for an office network.">
                  <StringList id={`${id}-addr`} value={policy.methods.addresses ?? []} placeholder="Add an address or CIDR…" disabled={!!readOnly} onChange={(l) => onChange(setAddresses(policy, l ?? []))} />
                </Field>
              )}
              {extra}
            </motion.div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function ListField({
  label,
  hint,
  error,
  placeholder,
  value,
  chips,
  readOnly,
  onChange,
}: {
  label: string;
  hint: string;
  error?: string;
  placeholder: string;
  value: string[] | null | undefined;
  chips?: string[];
  readOnly: boolean;
  onChange(l: string[]): void;
}) {
  const id = useId();
  const spring = useSpring("bouncy");
  return (
    <Field label={label} hint={hint} error={error} htmlFor={id}>
      <div className="flex flex-col gap-1.5">
        <StringList id={id} value={value ?? []} placeholder={placeholder} disabled={readOnly} invalid={!!error} onChange={(l) => onChange(l ?? [])} />
        {/* Chips sit in a reserved row once there are any, so adding one only removes that chip. */}
        {!!chips?.length && !readOnly && (
          <div className="flex min-h-6 flex-wrap items-center gap-1">
            <span className="text-2xs text-fg-subtle">Suggested:</span>
            <AnimatePresence initial={false} mode="popLayout">
              {chips.map((c) => (
                <motion.button
                  key={c}
                  type="button"
                  layout
                  initial={{ opacity: 0, scale: 0.9 }}
                  animate={{ opacity: 1, scale: 1 }}
                  exit={{ opacity: 0, scale: 0.9, transition: { duration: 0.12 } }}
                  transition={spring}
                  onClick={() => onChange(addOnce(value, c))}
                  className="k-ring inline-flex h-6 items-center gap-1 rounded-full bg-surface-3 px-2 font-mono text-2xs text-fg-muted outline-none transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.08] hover:text-fg active:scale-95"
                >
                  <Plus size={10} aria-hidden />
                  {c}
                </motion.button>
              ))}
            </AnimatePresence>
          </div>
        )}
      </div>
    </Field>
  );
}
