// Add or edit a federation trust rule. GitHub Actions mode builds the rule
// from a repository and a trigger; Custom mode takes any OIDC issuer.
//
// Why the GitHub rule pins the repository with a claim and keeps the subject
// generic (repo:*:<trigger>): repositories created after 2026-07-15 send the
// immutable subject repo:OWNER@ID/REPO@ID:… (GitHub OIDC reference,
// docs.github.com/en/actions/reference/security/oidc), so a literal
// "repo:acme/shop:" subject would silently stop matching after a rename or
// for new repositories, while the repository claim stays owner/name.
// repository_owner_id survives renames and transfers, so it is offered too.
//
// The right column previews live: the generated rule and example subjects
// marked pass/fail with the same glob rules as the server.
import { useQuery } from "@tanstack/react-query";
import { Check, FlaskConical, GitBranch, GitPullRequest, Plus, Server, Tag, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useRef, useState, type ReactNode } from "react";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { tokensApi } from "./api";
import { ScopePicker } from "./CreateDialog";
import {
  evaluate,
  failReason,
  GH_TRIGGER_DEFAULT,
  ghClaims,
  ghExamples,
  ghFormOf,
  ghFormProblems,
  ghName,
  ghSubject,
  GITHUB_ISSUER,
  humanDuration,
  normalizeRepo,
  parsePresets,
  presetOf,
  sampleClaims,
  scopePresets,
  trustProblems,
  ttlChoices,
  workflowYaml,
  type GhForm,
  type GhTrigger,
  type ScopePreset,
} from "./logic";
import { CodeBlock, GitHubMark, PassMark, ProblemCard, problemOf, type Problem } from "./parts";
import { putTrust, useTokenOptions } from "./queries";
import { TestBox } from "./TestBox";
import type { Trust, TrustInput } from "./types";

type Mode = "github" | "custom";
type Bottom = "workflow" | "test";
interface ClaimRow {
  id: number;
  key: string;
  value: string;
}

const TRIGGERS: { value: GhTrigger; label: string; icon: typeof GitBranch }[] = [
  { value: "branch", label: "Branch", icon: GitBranch },
  { value: "tag", label: "Tag", icon: Tag },
  { value: "environment", label: "Environment", icon: Server },
  { value: "pull_request", label: "Pull requests", icon: GitPullRequest },
];

let rowSeq = 0;

export function TrustWizard({ projectId, edit, open, onClose, initialBottom = "workflow" }: { projectId: string; edit?: Trust; open: boolean; onClose(): void; initialBottom?: Bottom }) {
  const opts = useTokenOptions().data;
  const limits = opts?.limits;
  const audienceDefault = limits?.defaultAudience || "kild";
  const dir = useQuery(projectsQuery).data;
  const me = useQuery(sessionQuery).data?.user;
  const ttlPresets = useSetting("ui.tokens.ttl_presets");
  const install = useSetting("ui.tokens.ci_install");
  const spring = useSpring("snappy");
  const ids = { name: useId(), repo: useId(), value: useId(), owner: useId(), issuer: useId(), aud: useId(), sub: useId() };
  const repoRef = useRef<HTMLInputElement>(null);

  const editGh = edit ? ghFormOf(edit) : null;
  const [mode, setMode] = useState<Mode>(edit && !editGh ? "custom" : "github");
  const [gh, setGh] = useState<GhForm>(editGh ?? { repo: "", trigger: "branch", value: GH_TRIGGER_DEFAULT.branch, ownerId: "" });
  const [name, setName] = useState(edit?.name ?? "");
  const [nameTouched, setNameTouched] = useState(!!edit);
  const [issuer, setIssuer] = useState(edit && !editGh ? edit.issuer : "");
  const [audience, setAudience] = useState(edit?.audience && edit.audience !== audienceDefault ? edit.audience : "");
  const [subject, setSubject] = useState(edit && !editGh ? edit.subject : "");
  const [rows, setRows] = useState<ClaimRow[]>(() => Object.entries(edit && !editGh ? (edit.claims ?? {}) : {}).map(([key, value]) => ({ id: ++rowSeq, key, value })));
  const [envId, setEnvId] = useState(edit?.environmentId ?? "");
  const [preset, setPreset] = useState<ScopePreset["id"]>(edit ? presetOf("fed", edit.scopes) : "deploy");
  const [custom, setCustom] = useState<string[]>(edit?.scopes ?? []);
  const ttls = ttlChoices(parsePresets(ttlPresets), limits);
  const [ttl, setTtl] = useState<number | null>(edit ? edit.ttlSeconds * 1000 : null);
  const ttlMs = ttl ?? (limits?.federatedTtlSeconds ?? 900) * 1000;
  const [bottom, setBottom] = useState<Bottom>(initialBottom);
  const [tried, setTried] = useState(false);
  const [problem, setProblem] = useState<Problem | null>(null);
  const [saved, setSaved] = useState<Trust | null>(null);
  const [trySub, setTrySub] = useState("");

  const envs = dir?.environments.filter((e) => e.projectId === projectId) ?? [];
  const project = dir?.projects.find((p) => p.id === projectId);
  const presets = scopePresets("fed");
  const scopes = preset === "custom" ? custom : presets.find((p) => p.id === preset)!.scopes;
  const claimsObj = Object.fromEntries(rows.filter((r) => r.key.trim() || r.value.trim()).map((r) => [r.key.trim(), r.value.trim()]));
  const effName = mode === "github" && !nameTouched ? ghName(gh) : name;

  const input: TrustInput =
      mode === "github"
        ? { name: effName.trim(), provider: "github", issuer: GITHUB_ISSUER, audience: audience.trim() || undefined, subject: ghSubject(gh), claims: ghClaims(gh), environmentId: envId || undefined, scopes: scopes.length ? scopes : undefined, ttlSeconds: Math.round(ttlMs / 1000), disabled: edit?.disabled }
        : { name: effName.trim(), provider: "custom", issuer: issuer.trim(), audience: audience.trim() || undefined, subject: subject.trim(), claims: Object.keys(claimsObj).length ? claimsObj : undefined, environmentId: envId || undefined, scopes: scopes.length ? scopes : undefined, ttlSeconds: Math.round(ttlMs / 1000), disabled: edit?.disabled };
  const ghErr = mode === "github" ? ghFormProblems(gh) : {};
  const ruleErr = trustProblems(input);
  const scopeErr = preset === "custom" && !custom.length ? "Pick at least one scope, or choose a preset." : undefined;
  const valid = !Object.keys(ghErr).length && !Object.keys(ruleErr).length && !scopeErr;
  const show = <T extends string>(o: Partial<Record<T, string>>, k: T) => (tried ? o[k] : undefined);

  const save = async () => {
    setTried(true);
    if (!valid) {
      if (ghErr.repo) repoRef.current?.focus();
      return;
    }
    setProblem(null);
    try {
      const t = edit ? await tokensApi.updateTrust(projectId, edit.id, input) : await tokensApi.createTrust(projectId, input);
      putTrust(queryClient, t);
      setSaved(t);
    } catch (err) {
      setProblem(problemOf(err));
    }
  };

  const yaml = workflowYaml({ url: location.origin, trustId: saved?.id ?? edit?.id ?? "<shown after you save>", audience: input.audience || audienceDefault, form: mode === "github" ? gh : null, install });
  const setTrigger = (t: GhTrigger) => setGh((g) => ({ ...g, trigger: t, value: GH_TRIGGER_DEFAULT[t] }));

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={saved ? (edit ? "Trust rule saved" : "Trust rule added") : edit ? `Edit “${edit.name}”` : "Add trust rule"}
      description={saved ? `CI matching “${saved.name}” can now get short-lived Kild tokens for ${project?.name ?? "this project"}. Add the workflow below to the repository.` : `CI exchanges its OIDC token for a short-lived Kild token in ${project?.name ?? "this project"}: no stored secret to leak or rotate.`}
      initialFocus={repoRef}
      footer={
        saved ? (
          <Button variant="primary" onClick={onClose}>
            Done
          </Button>
        ) : (
          <>
            {edit && me && edit.ownerId !== me.id && <span className="mr-auto text-2xs text-warning">Saving makes you the owner: tokens it issues will act as you.</span>}
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button variant="primary" onClick={save} disabled={tried && !valid}>
              {edit ? "Save rule" : "Add rule"}
            </Button>
          </>
        )
      }
    >
      {saved ? (
        <Saved trust={saved} yaml={yaml} />
      ) : (
        <div className="flex flex-col gap-4">
          <div className="grid grid-cols-[minmax(0,1fr)_280px] gap-5">
            {/* ---- form ---- */}
            <div className="flex min-w-0 flex-col gap-1">
              <Segmented<Mode>
                value={mode}
                onChange={setMode}
                aria-label="Provider"
                className="self-start"
                items={[
                  { value: "github", label: "GitHub Actions" },
                  { value: "custom", label: "Custom OIDC issuer" },
                ]}
              />
              <AnimatePresence initial={false} mode="popLayout">
                {mode === "github" ? (
                  <motion.div key="gh" initial={{ opacity: 0, x: -8 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0, x: -8 }} transition={spring} className="mt-3 flex flex-col gap-1">
                    <Field label="Repository" htmlFor={ids.repo} error={show(ghErr, "repo")} hint="owner/name. A pasted GitHub URL works too.">
                      <div className="relative">
                        <span className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-fg-subtle">
                          <GitHubMark size={13} />
                        </span>
                        <Input
                          ref={repoRef}
                          id={ids.repo}
                          mono
                          value={gh.repo}
                          onChange={(e) => setGh((g) => ({ ...g, repo: e.target.value }))}
                          onBlur={() => setGh((g) => ({ ...g, repo: normalizeRepo(g.repo) }))}
                          placeholder="acme/shop"
                          autoComplete="off"
                          spellCheck={false}
                          aria-invalid={!!show(ghErr, "repo") || undefined}
                          className="pl-7"
                        />
                      </div>
                    </Field>
                    <div className="flex flex-col gap-1.5">
                      <span className="text-xs font-medium text-fg-muted">Runs on</span>
                      <Segmented<GhTrigger> value={gh.trigger} onChange={setTrigger} aria-label="Trigger" items={TRIGGERS} size="sm" className="self-start" />
                    </div>
                    <div className="mt-2 h-[62px]">
                      <AnimatePresence initial={false} mode="popLayout">
                        {gh.trigger !== "pull_request" ? (
                          <motion.div key={gh.trigger} initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: -4 }} transition={spring}>
                            <Field
                              label={gh.trigger === "branch" ? "Branch" : gh.trigger === "tag" ? "Tag" : "GitHub environment"}
                              htmlFor={ids.value}
                              error={show(ghErr, "value")}
                              hint={gh.trigger === "branch" ? "Exact name or a pattern: release/*. Jobs with environment: get an environment subject instead." : gh.trigger === "tag" ? "A pattern like v* or v1.*" : "Jobs that declare environment: with this name. Pair it with GitHub's required reviewers."}
                            >
                              <Input id={ids.value} mono value={gh.value} onChange={(e) => setGh((g) => ({ ...g, value: e.target.value }))} autoComplete="off" spellCheck={false} aria-invalid={!!show(ghErr, "value") || undefined} />
                            </Field>
                          </motion.div>
                        ) : (
                          <motion.p key="pr" initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: -4 }} transition={spring} className="pt-5 text-xs text-pretty text-warning">
                            Pull requests from forks don't get OIDC tokens, but any branch in the repository can open one. Prefer Read only scopes here.
                          </motion.p>
                        )}
                      </AnimatePresence>
                    </div>
                    <Field label="Repository owner id (optional)" htmlFor={ids.owner} error={show(ghErr, "ownerId")} hint="Survives renames and transfers. gh api users/OWNER --jq .id">
                      <Input id={ids.owner} mono inputMode="numeric" value={gh.ownerId} onChange={(e) => setGh((g) => ({ ...g, ownerId: e.target.value.trim() }))} placeholder="1234567" autoComplete="off" aria-invalid={!!show(ghErr, "ownerId") || undefined} />
                    </Field>
                  </motion.div>
                ) : (
                  <motion.div key="custom" initial={{ opacity: 0, x: 8 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0, x: 8 }} transition={spring} className="mt-3 flex flex-col gap-1">
                    <Field label="Issuer" htmlFor={ids.issuer} error={show(ruleErr, "issuer")} hint="Exactly the token's iss claim, e.g. https://gitlab.com">
                      <Input id={ids.issuer} mono value={issuer} onChange={(e) => setIssuer(e.target.value)} placeholder="https://gitlab.com" autoComplete="off" spellCheck={false} aria-invalid={!!show(ruleErr, "issuer") || undefined} />
                    </Field>
                    <Field label="Subject pattern" htmlFor={ids.sub} error={show(ruleErr, "subject")} hint="* matches anything (including : and /), ? one character.">
                      <Input id={ids.sub} mono value={subject} onChange={(e) => setSubject(e.target.value)} placeholder="project_path:acme/shop:ref_type:branch:ref:main" autoComplete="off" spellCheck={false} aria-invalid={!!show(ruleErr, "subject") || undefined} />
                    </Field>
                    <ClaimRows rows={rows} onChange={setRows} error={show(ruleErr, "claims")} />
                  </motion.div>
                )}
              </AnimatePresence>

              <Field label="Audience" htmlFor={ids.aud} hint={`The aud CI requests. Empty: ${audienceDefault} (the server default).`}>
                <Input id={ids.aud} mono value={audience} onChange={(e) => setAudience(e.target.value)} placeholder={audienceDefault} autoComplete="off" spellCheck={false} />
              </Field>

              <div className="grid grid-cols-2 gap-3">
                <Field label="Acts in">
                  <Select value={envId || "*"} onChange={(v) => setEnvId(v === "*" ? "" : v)} aria-label="Environment" className="w-full" items={[{ value: "*", label: "Whole project" }, ...envs.map((e) => ({ value: e.id, label: e.name, hint: e.protected ? "protected" : undefined }))]} />
                </Field>
                <Field label="Name" htmlFor={ids.name} error={show(ruleErr, "name")}>
                  <Input
                    id={ids.name}
                    value={effName}
                    onChange={(e) => {
                      setNameTouched(true);
                      setName(e.target.value);
                    }}
                    maxLength={100}
                    autoComplete="off"
                    aria-invalid={!!show(ruleErr, "name") || undefined}
                  />
                </Field>
              </div>

              <div className="flex flex-col gap-1.5">
                <span className="text-xs font-medium text-fg-muted">Access</span>
                <Segmented<ScopePreset["id"]> value={preset} onChange={setPreset} aria-label="Scopes" size="sm" className="self-start" items={presets.map((p) => ({ value: p.id, label: p.label }))} />
                <p className="text-2xs text-fg-subtle">{presets.find((p) => p.id === preset)!.hint} Federated tokens never manage.</p>
                <AnimatePresence initial={false}>
                  {preset === "custom" && (
                    <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                      <ScopePicker type="fed" value={custom} onChange={setCustom} all={opts?.scopes ?? []} />
                      <p className={cn("h-4 text-2xs text-danger", !(tried && scopeErr) && "invisible")}>{scopeErr}</p>
                    </motion.div>
                  )}
                </AnimatePresence>
              </div>

              <div className="mt-2 flex flex-col gap-1.5">
                <span className="text-xs font-medium text-fg-muted">Token lifetime</span>
                <Segmented<string> value={String(ttlMs)} onChange={(v) => setTtl(Number(v))} aria-label="Token lifetime" size="sm" className="self-start" items={ttls.map((c) => ({ value: String(c.ms), label: c.label, disabled: c.disabled }))} />
                <p className="text-2xs text-fg-subtle">Each CI run gets a token for {humanDuration(ttlMs)}. Long jobs exchange again on their own.</p>
              </div>
            </div>

            {/* ---- live preview ---- */}
            <Preview input={input} audienceDefault={audienceDefault} mode={mode} gh={gh} pins={tried || mode === "custom" || gh.repo ? ruleErr.pins : undefined} trySub={trySub} onTrySub={setTrySub} />
          </div>

          {problem && <ProblemCard problem={problem} />}

          <div className="flex flex-col gap-2 border-t border-line pt-3">
            <Segmented<Bottom>
              value={bottom}
              onChange={setBottom}
              size="sm"
              aria-label="Workflow or test"
              className="self-start"
              items={[
                { value: "workflow", label: mode === "github" ? "Workflow" : "How CI uses it" },
                { value: "test", label: "Test with a token", icon: FlaskConical },
              ]}
            />
            {bottom === "workflow" ? (
              mode === "github" ? (
                <CodeBlock code={yaml} what="workflow" maxHeight={260} />
              ) : (
                <CodeBlock what="commands" code={`# In the CI job, with the OIDC token in $OIDC_TOKEN:\nexport KILD_URL=${location.origin}\nexport KILD_TRUST_ID=${edit?.id ?? "<shown after you save>"}\nexport KILD_TOKEN="$(KILD_OIDC_TOKEN=$OIDC_TOKEN kild auth exchange)"\nkild up --yes`} />
              )
            ) : (
              <TestBox projectId={projectId} target={() => ({ rule: input })} sample={() => sampleClaims(mode === "github" ? gh : null, input.audience || audienceDefault)} disabled={mode === "custom" && !input.issuer ? "Enter the issuer first" : undefined} />
            )}
          </div>
        </div>
      )}
    </Dialog>
  );
}

// ---------------------------------------------------------------- preview

function Preview({ input, audienceDefault, mode, gh, pins, trySub, onTrySub }: { input: TrustInput; audienceDefault: string; mode: Mode; gh: GhForm; pins?: string; trySub: string; onTrySub(v: string): void }) {
  const stagger = useSetting("ui.tokens.list_stagger");
  const examples = mode === "github" ? ghExamples(gh) : [];
  const custom = mode === "custom" && trySub.trim() ? evaluate(input, { sub: trySub.trim(), ...(input.claims ?? {}) }) : null;
  return (
    <aside className="flex min-w-0 flex-col gap-3 rounded-lg bg-canvas/70 p-3 shadow-[0_0_0_1px_var(--color-line)]" aria-label="Live preview">
      <div>
        <h3 className="mb-1.5 text-2xs font-medium tracking-wide text-fg-subtle uppercase">Rule</h3>
        <dl className="flex flex-col gap-1 font-mono text-[11px]">
          <KV k="iss" v={input.issuer || "—"} />
          <KV k="aud" v={input.audience || audienceDefault} />
          <KV k="sub" v={input.subject || "—"} />
          {Object.entries(input.claims ?? {}).map(([k, v]) => (
            <KV key={k} k={k} v={v} />
          ))}
        </dl>
      </div>
      <AnimatePresence initial={false}>
        {pins && (
          <motion.p initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} className="overflow-hidden text-2xs text-pretty text-danger" role="alert">
            {pins}
          </motion.p>
        )}
      </AnimatePresence>
      {mode === "github" ? (
        <div>
          <h3 className="mb-1.5 text-2xs font-medium tracking-wide text-fg-subtle uppercase">Would it match?</h3>
          <ul className="flex flex-col gap-1.5">
            {examples.map((ex, i) => {
              const r = evaluate(input, { sub: ex.sub, ...ex.claims });
              return (
                <li key={`${i}-${ex.label}`} className="flex items-start gap-2">
                  {/* key on pass: the mark re-springs whenever the answer flips */}
                  <span className="mt-0.5">
                    <PassMark key={String(r.pass)} pass={r.pass} delay={(i * stagger) / 1000} />
                  </span>
                  <span className="min-w-0">
                    <span className="block truncate text-xs text-fg">{ex.label}</span>
                    <span className="block truncate font-mono text-[10px] text-fg-subtle" title={ex.sub}>
                      {ex.sub}
                    </span>
                    {!r.pass && <span className="block truncate text-[10px] text-fg-faint">{failReason(r.checks)}</span>}
                  </span>
                </li>
              );
            })}
          </ul>
        </div>
      ) : (
        <div className="flex flex-col gap-1.5">
          <h3 className="text-2xs font-medium tracking-wide text-fg-subtle uppercase">Try a subject</h3>
          <Input mono value={trySub} onChange={(e) => onTrySub(e.target.value)} placeholder="paste a sub claim" aria-label="Subject to try" className="text-[11px]" />
          <div className="flex h-5 items-center gap-2 text-2xs">
            {custom && (
              <>
                <PassMark key={String(custom.pass)} pass={custom.pass} />
                <span className={custom.pass ? "text-live" : "text-fg-muted"}>{custom.pass ? "Matches (claims as set above)" : failReason(custom.checks)}</span>
              </>
            )}
          </div>
        </div>
      )}
    </aside>
  );
}

function KV({ k, v }: { k: string; v: string }) {
  const reduce = useReduce();
  return (
    <div className="flex min-w-0 gap-2">
      <dt className="w-[52px] shrink-0 truncate text-fg-faint">{k}</dt>
      {/* key on the value: a change flashes once, so you see what your typing did */}
      <motion.dd key={v} initial={reduce ? false : { backgroundColor: "color-mix(in oklab, var(--color-accent) 22%, transparent)" }} animate={{ backgroundColor: "rgba(0,0,0,0)" }} transition={{ duration: 0.6 }} className="min-w-0 flex-1 rounded-[3px] break-all text-fg-muted">
        {v}
      </motion.dd>
    </div>
  );
}

// ---------------------------------------------------------------- claim rows

function ClaimRows({ rows, onChange, error }: { rows: ClaimRow[]; onChange(r: ClaimRow[]): void; error?: string }) {
  const spring = useSpring("snappy");
  const set = (id: number, patch: Partial<ClaimRow>) => onChange(rows.map((r) => (r.id === id ? { ...r, ...patch } : r)));
  return (
    <div className="flex flex-col gap-1.5">
      <span className="text-xs font-medium text-fg-muted">Claim conditions</span>
      <AnimatePresence initial={false}>
        {rows.map((r) => (
          <motion.div key={r.id} initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex items-center gap-1.5 pb-0.5">
              <Input mono value={r.key} onChange={(e) => set(r.id, { key: e.target.value })} placeholder="claim" aria-label="Claim name" className="w-32" />
              <span className="text-fg-faint">=</span>
              <Input mono value={r.value} onChange={(e) => set(r.id, { value: e.target.value })} placeholder="glob" aria-label="Claim pattern" />
              <IconButton label="Remove condition" icon={X} size="icon-sm" onClick={() => onChange(rows.filter((x) => x.id !== r.id))} />
            </div>
          </motion.div>
        ))}
      </AnimatePresence>
      <div className="flex h-6 items-center gap-2">
        <Button size="xs" variant="ghost" icon={Plus} onClick={() => onChange([...rows, { id: ++rowSeq, key: "", value: "" }])} disabled={rows.length >= 20}>
          Add condition
        </Button>
        <span className={cn("min-w-0 truncate text-2xs text-danger", !error && "invisible")} role={error ? "alert" : undefined}>
          {error}
        </span>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------- saved

function Saved({ trust, yaml }: { trust: Trust; yaml: string }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <div className="flex flex-col gap-3">
      <motion.div initial={{ opacity: 0, scale: reduce ? 1 : 0.9 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="flex items-center gap-3 rounded-md bg-live/8 p-3 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-live)_30%,transparent)]">
        <motion.span initial={{ scale: reduce ? 1 : 0, rotate: reduce ? 0 : -30 }} animate={{ scale: 1, rotate: 0 }} transition={{ ...spring, delay: 0.08 }} className="grid size-8 place-items-center rounded-full bg-live text-bg">
          <Check size={16} strokeWidth={3} />
        </motion.span>
        <div className="min-w-0 text-xs">
          <p className="font-medium text-fg">{trust.name}</p>
          <p className="truncate font-mono text-2xs text-fg-subtle">
            {trust.id} · sub {trust.subject}
          </p>
        </div>
      </motion.div>
      <Labeled label="Add this workflow to the repository">
        <CodeBlock code={yaml} what="workflow" maxHeight={320} />
      </Labeled>
    </div>
  );
}

function Labeled({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-1.5">
      <span className="text-xs font-medium text-fg-muted">{label}</span>
      {children}
    </div>
  );
}

