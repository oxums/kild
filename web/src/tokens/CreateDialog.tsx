// Create an API token. One dialog, two steps: the form (type with a one-line
// explanation, binding only when the type needs one, scope presets from
// /v1/token-options, expiry presets capped at the type's maximum, inline
// what/why/fix validation), then the shown-once secret.
//
// Patterns: GitHub fine-grained PATs and Vercel tokens (pick the narrowest
// scope, expiry always set, presets 7/30/90 days + custom date), Fly.io deploy
// tokens (bound to one app, deploy only) — see the research notes in the PR.
import { useQuery } from "@tanstack/react-query";
import { FolderKanban, Rocket, User, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useRef, useState, type FormEvent, type ReactNode } from "react";
import { projectsQuery } from "@/api/queries";
import { useAppContext } from "@/app/context";
import { queryClient } from "@/app/queryClient";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { tokensApi } from "./api";
import {
  allowedScopes,
  bindingLabel,
  countdown,
  customExpiry,
  dateInput,
  defaultExpiry,
  expiryChoices,
  fullDate,
  humanDuration,
  maxLifetime,
  parsePresets,
  scopePresets,
  TYPE_BLURB,
  type ScopePreset,
} from "./logic";
import { ProblemCard, problemOf, TypeChip, useNow, type Problem } from "./parts";
import { putTokens, useTokenOptions } from "./queries";
import { SecretFooter, SecretPanel, useSecretGuard } from "./SecretPanel";
import type { CreatableType, NewToken } from "./types";

const TYPES: { value: CreatableType; label: string; icon: LucideIcon }[] = [
  { value: "pat", label: "Personal", icon: User },
  { value: "prj", label: "Project", icon: FolderKanban },
  { value: "dep", label: "Deploy", icon: Rocket },
];
const NAME_HINT: Record<CreatableType, string> = { pat: "e.g. laptop CLI", prj: "e.g. GitHub Actions · shop", dep: "e.g. deploy bot" };
const WHOLE = "*";

export function CreateTokenDialog({ open, onClose, initialType = "pat" }: { open: boolean; onClose(): void; initialType?: CreatableType }) {
  const opts = useTokenOptions().data;
  const dir = useQuery(projectsQuery).data;
  const ctx = useAppContext();
  const presetSetting = useSetting("ui.tokens.expiry_presets");
  const defaultSetting = useSetting("ui.tokens.default_expiry");
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const nameId = useId();
  const nameRef = useRef<HTMLInputElement>(null);
  const now = useNow();

  const [type, setType] = useState<CreatableType>(initialType);
  const [name, setName] = useState("");
  const firstProject = dir?.projects.find((p) => p.id === ctx.projectId)?.id ?? dir?.projects[0]?.id ?? "";
  const [projectId, setProjectId] = useState<string | null>(null);
  const pid = projectId ?? firstProject;
  const envs = dir?.environments.filter((e) => e.projectId === pid) ?? [];
  const [envId, setEnvId] = useState<string | null>(null);
  const env = envId ?? (envs.find((e) => e.id === ctx.envId)?.id ?? envs[0]?.id ?? "");
  const [preset, setPreset] = useState<ScopePreset["id"] | null>(null);
  const presets = scopePresets(type);
  const presetId = preset && presets.some((p) => p.id === preset) ? preset : presets[0]!.id;
  const [custom, setCustom] = useState<string[]>([]);
  const maxMs = maxLifetime(opts?.limits, type);
  const choices = expiryChoices(parsePresets(presetSetting), maxMs, type);
  const [expiry, setExpiry] = useState<number | "custom" | null>(null);
  const defMs = defaultExpiry(defaultSetting, maxMs);
  const expiryMs = expiry === null ? (choices.find((c) => c.ms === defMs && !c.disabled)?.ms ?? choices.find((c) => !c.disabled)?.ms ?? defMs) : expiry;
  const [date, setDate] = useState("");
  const [tried, setTried] = useState(false);
  const [problem, setProblem] = useState<Problem | null>(null);
  const [result, setResult] = useState<NewToken | null>(null);
  const guard = useSecretGuard();

  const scopes = presetId === "custom" ? custom : presets.find((p) => p.id === presetId)!.scopes;
  const custExp = expiryMs === "custom" ? customExpiry(date, maxMs, type, now) : null;
  const errors = {
    name: !name.trim() ? "Name it after where it's used, so you know what breaks if you revoke it." : name.length > 200 ? "At most 200 characters." : undefined,
    project: type !== "pat" && !pid ? "Create a project first: tokens bound to a project need one." : undefined,
    env: type === "dep" && (!env || env === WHOLE) ? "Deploy tokens act in exactly one environment; pick it." : undefined,
    scopes: presetId === "custom" && !custom.length ? "Pick at least one scope, or choose a preset." : undefined,
    expiry: custExp && "error" in custExp ? custExp.error : undefined,
  };
  const valid = !Object.values(errors).some(Boolean);
  const show = (k: keyof typeof errors) => (tried ? errors[k] : undefined);

  const submit = async (e?: FormEvent) => {
    e?.preventDefault();
    setTried(true);
    if (!valid) {
      if (errors.name) nameRef.current?.focus();
      return;
    }
    setProblem(null);
    const ms = expiryMs === "custom" ? (custExp as { ms: number }).ms : expiryMs;
    try {
      const r = await tokensApi.create({
        type,
        name: name.trim(),
        environmentId: type !== "pat" && env && env !== WHOLE ? env : undefined,
        projectId: type === "prj" && env === WHOLE ? pid : undefined,
        scopes: scopes.length ? scopes : undefined,
        expiresAt: new Date(new Date().getTime() + ms).toISOString(),
      });
      putTokens(queryClient, r.token);
      setResult(r);
    } catch (err) {
      setProblem(problemOf(err));
    }
  };

  const close = () => {
    if (guard.guardClose(!!result)) onClose();
  };

  const envItems = [
    ...(type === "prj" ? [{ value: WHOLE, label: "Whole project" }] : []),
    ...envs.map((e) => ({ value: e.id, label: e.name, hint: e.protected ? "protected" : undefined })),
  ];

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      title={result ? "Token created" : "New API token"}
      description={result ? <span className="flex items-center gap-2"><TypeChip type={result.token.type} /> {result.token.name} · {bindingLabel(result.token, dir)} · expires {fullDate(result.token.expiresAt)}</span> : "Tokens let scripts, CI and apps use the Kild API as you, within the limits you set here."}
      initialFocus={nameRef}
      footer={
        result ? (
          <SecretFooter copied={guard.copied} asking={guard.asking} nudge={guard.nudge} onAsk={guard.setAsking} onDone={onClose} />
        ) : (
          <>
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button variant="primary" onClick={() => submit()} disabled={tried && !valid}>
              Create token
            </Button>
          </>
        )
      }
    >
      {result ? (
        <SecretPanel secret={result.secret} onCopied={guard.markCopied} />
      ) : (
        <form onSubmit={submit} className="flex flex-col gap-1">
          <Row label="Type">
            <Segmented<CreatableType>
              value={type}
              onChange={(t) => {
                setType(t);
                setPreset(null);
                setExpiry(null);
              }}
              aria-label="Token type"
              className="self-start"
              items={TYPES}
            />
            {/* All blurbs share one grid cell: the tallest sets the height, so switching never shifts. */}
            <div className="mt-1.5 grid text-xs text-fg-subtle">
              {TYPES.map((t) => (
                <p key={t.value} aria-hidden={t.value !== type} className={cn("col-start-1 row-start-1 text-pretty transition-[opacity,translate,filter] duration-200 ease-out", t.value === type ? "opacity-100" : "pointer-events-none translate-y-0.5 opacity-0 blur-[2px]")}>
                  {TYPE_BLURB[t.value]}
                </p>
              ))}
            </div>
          </Row>

          <Field label="Name" htmlFor={nameId} error={show("name")} className="mt-2">
            <Input ref={nameRef} id={nameId} value={name} maxLength={200} autoComplete="off" spellCheck={false} placeholder={NAME_HINT[type]} onKeyDown={(e) => e.key === "Enter" && (e.preventDefault(), void submit())} aria-invalid={!!show("name") || undefined} onChange={(e) => setName(e.target.value)} />
          </Field>

          <AnimatePresence initial={false}>
            {type !== "pat" && (
              <motion.div key="binding" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                <div className="grid grid-cols-2 gap-3">
                  <Field label="Project" error={show("project")}>
                    <Select
                      value={pid}
                      onChange={(v) => {
                        setProjectId(v);
                        setEnvId(null);
                      }}
                      aria-label="Project"
                      items={(dir?.projects ?? []).map((p) => ({ value: p.id, label: p.name }))}
                      placeholder="No projects yet"
                      className="w-full"
                    />
                  </Field>
                  <Field label="Environment" error={show("env")} hint={type === "prj" && env === WHOLE ? "Reaches every environment and can read the project." : undefined}>
                    <Select value={env} onChange={setEnvId} aria-label="Environment" items={envItems} placeholder="Pick an environment" className="w-full" />
                  </Field>
                </div>
              </motion.div>
            )}
          </AnimatePresence>

          <Row label="Access">
            <Segmented<ScopePreset["id"]> value={presetId} onChange={setPreset} aria-label="Scope preset" className="self-start" items={presets.map((p) => ({ value: p.id, label: p.label }))} />
            <div className="mt-1.5 grid text-xs text-fg-subtle">
              {presets.map((p) => (
                <p key={p.id} aria-hidden={p.id !== presetId} className={cn("col-start-1 row-start-1 text-pretty transition-[opacity,filter] duration-200", p.id === presetId ? "opacity-100" : "opacity-0 blur-[2px]")}>
                  {p.hint}
                </p>
              ))}
            </div>
            <AnimatePresence initial={false}>
              {presetId === "custom" && (
                <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                  <ScopePicker type={type} value={custom} onChange={setCustom} all={opts?.scopes ?? []} />
                  <p className={cn("h-4 text-2xs text-danger transition-opacity", show("scopes") ? "opacity-100" : "opacity-0")} role={show("scopes") ? "alert" : undefined}>
                    {errors.scopes}
                  </p>
                </motion.div>
              )}
            </AnimatePresence>
          </Row>

          <Row label="Expires">
            <Segmented<string>
              value={String(expiryMs)}
              onChange={(v) => setExpiry(v === "custom" ? "custom" : Number(v))}
              aria-label="Expiry"
              className="self-start"
              items={[...choices.map((c) => ({ value: String(c.ms), label: c.label, disabled: c.disabled })), { value: "custom", label: "Custom date" }]}
            />
            <div className="mt-1.5 flex h-8 items-center gap-2 text-xs text-fg-subtle">
              {expiryMs === "custom" ? (
                <>
                  <Input
                    type="date"
                    aria-label="Expiry date"
                    value={date}
                    min={dateInput(now + 86_400_000)}
                    max={maxMs ? dateInput(now + maxMs) : undefined}
                    onChange={(e) => setDate(e.target.value)}
                    aria-invalid={!!show("expiry") || undefined}
                    className={cn("w-40 [color-scheme:dark]", reduce || "k-rise")}
                  />
                  <span className={cn("min-w-0 truncate", errors.expiry && (tried || date) ? "text-danger" : undefined)} role={errors.expiry && (tried || date) ? "alert" : undefined}>
                    {errors.expiry && (tried || date) ? errors.expiry : custExp && "ms" in custExp ? `Expires ${fullDate(new Date(now + custExp.ms).toISOString())}` : ""}
                  </span>
                </>
              ) : (
                <span className="tabular">
                  Expires {fullDate(new Date(now + expiryMs).toISOString())} · {countdown(new Date(now + expiryMs).toISOString())}
                  {maxMs > 0 && <span className="text-fg-faint"> · at most {humanDuration(maxMs)}</span>}
                </span>
              )}
            </div>
          </Row>

          {problem && <ProblemCard problem={problem} className="mt-2" />}
        </form>
      )}
    </Dialog>
  );
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-1.5 pt-2">
      <span className="text-xs font-medium text-fg-muted">{label}</span>
      {children}
    </div>
  );
}

/** Scope toggles: each a chip with its description in the tooltip-free second line. */
export function ScopePicker({ type, value, onChange, all }: { type: CreatableType | "fed"; value: string[]; onChange(v: string[]): void; all: { scope: string; title: string; description: string }[] }) {
  const spring = useSpring("bouncy");
  const list = allowedScopes(type, all);
  return (
    <div className="mt-2 grid grid-cols-2 gap-1.5">
      {list.map((s) => {
        const on = value.includes(s.scope);
        return (
          <button
            key={s.scope}
            type="button"
            // a button with role=checkbox is the APG checkbox pattern, styled as a card
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role
            role="checkbox"
            aria-label={s.title}
            aria-checked={on}
            onClick={() => onChange(on ? value.filter((x) => x !== s.scope) : [...value, s.scope])}
            className={cn(
              "k-ring flex items-start gap-2 rounded-sm px-2.5 py-1.5 text-left outline-none transition-[background-color,box-shadow,scale] duration-150 active:scale-[0.98]",
              on ? "bg-accent/12 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_45%,transparent)]" : "bg-surface-2 shadow-[0_0_0_1px_var(--color-line)] hover:bg-surface-3",
            )}
          >
            <span className={cn("mt-0.5 grid size-3.5 shrink-0 place-items-center rounded-[4px] transition-colors", on ? "bg-accent text-bg" : "bg-surface-3 shadow-[inset_0_0_0_1px_var(--color-line-strong)]")}>
              <AnimatePresence initial={false}>
                {on && (
                  <motion.svg key="c" viewBox="0 0 16 16" width="10" height="10" fill="none" stroke="currentColor" strokeWidth="2.8" strokeLinecap="round" strokeLinejoin="round" initial={{ scale: 0 }} animate={{ scale: 1 }} exit={{ scale: 0 }} transition={spring} aria-hidden>
                    <path d="M3.5 8.5l3 3 6-7" />
                  </motion.svg>
                )}
              </AnimatePresence>
            </span>
            <span className="min-w-0">
              <span className="block text-xs text-fg">
                {s.title} <span className="font-mono text-[10px] text-fg-subtle">{s.scope}</span>
              </span>
              <span className="block text-2xs leading-4 text-pretty text-fg-subtle">{s.description}</span>
            </span>
          </button>
        );
      })}
    </div>
  );
}

