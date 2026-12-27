// Add or change a registry login (D372). Pick the registry, make the token on
// the page the link opens (its boxes are ticked where the registry allows it),
// paste it. The registry is asked before anything is saved. On GitHub one
// button connects an account instead; a whole Docker config.json in the token
// field brings all of its logins.
//
// Research: GitHub's device flow (the code is shown with a copy button, the
// browser page is opened by the person, RFC 8628 section 3.3), Dokploy and
// Portainer (test before saving), NN/g on inline validation (say it beside
// the field, after the input is done), Apple HIG on sheets (one task, the
// main button last).
import { useQueryClient } from "@tanstack/react-query";
import { ArrowUpRight, ChevronRight, KeyRound, Package, Plus, RotateCw, ShieldCheck } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { api, ApiError } from "@/api/api";
import { DocsLink, Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton, copyText } from "@/panel/CopyButton";
import { errText } from "@/traces/http";
import { GitHubMark } from "@/sources/parts";
import { Button } from "@/ui/button";
import { CheckButton } from "@/ui/check-button";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import { rovingKeys } from "@/ui/roving";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { registriesApi, registryKey, useRegistryLogins, type Flow, type Imported, type Preset, type RegistryLoginIn, type RegistryLoginPlace, type RegistryLoginsView, type Result } from "./api";
import { connectedAs, dockerConfigHosts, health, hostOf, imageHost, listed, loginName, presetOf } from "./logic";
import { RegistryIcon, Verdict } from "./parts";
import type { AskLogin } from "./store";

const GUIDE = "../site/src/content/docs/guides/private-registries.mdx";

export function LoginSheet({ ask, open, onClose }: { ask: AskLogin; open: boolean; onClose(): void }) {
  const q = useRegistryLogins(ask, { image: ask.image });
  const host = ask.edit?.host ?? ask.host ?? (ask.image ? imageHost(ask.image) : "");
  const [done, setDone] = useState<Done | null>(null);
  const qc = useQueryClient();
  const end = (d: Done) => {
    void qc.invalidateQueries({ queryKey: registryKey.all });
    void qc.invalidateQueries({ queryKey: ["image-platforms"] }); // the note beside an image it could not read
    if (ask.deploy || d.imported) return setDone(d);
    toast({ tone: "success", title: ask.edit ? `The login for ${d.host} is changed` : `Kild signs in to ${d.host} now`, description: "The next pull uses it." });
    onClose();
  };
  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={ask.edit ? `Login for ${loginName(ask.edit)}` : host ? `Add a login for ${host}` : "Add a registry login"}
      description={
        <>
          For private images, and for a higher limit on Docker Hub. The token is stored encrypted, goes to its own registry only and is never shown again. <DocsLink href={GUIDE}>Guide</DocsLink>
        </>
      }
    >
      {done ? (
        <Finished done={done} ask={ask} onClose={onClose} />
      ) : q.data ? (
        <Form ask={ask} host={host} view={q.data} onDone={end} />
      ) : q.error ? (
        <EmptyState icon={KeyRound} title="Couldn't load the registry logins" body={errText(q.error)} action={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />
      ) : (
        <div className="flex flex-col gap-4" aria-busy aria-label="Loading">
          <Skeleton className="h-31 rounded-md" />
          <Skeleton className="h-40 rounded-md" />
        </div>
      )}
    </Sheet>
  );
}

interface Done {
  host: string;
  message?: string;
  imported?: Imported;
}

const label = (p: RegistryLoginPlace) => (p.scope === "instance" ? "Every project of this Kild" : p.scope === "workspace" ? `Every project in ${p.name}` : `Only ${p.name}`);

function Form({ ask, host: asked, view, onDone }: { ask: AskLogin; host: string; view: RegistryLoginsView; onDone(d: Done): void }) {
  const { edit } = ask;
  const places = view.places.filter((p) => p.manage);
  const [at, setAt] = useState(0);
  const [preset, setPreset] = useState<Preset>(() => (asked ? presetOf(view.presets, asked)! : view.presets[0]!));
  const [host, setHost] = useState(asked || (preset.host ?? ""));
  const [user, setUser] = useState(edit?.username ?? preset.user ?? "");
  const [token, setToken] = useState("");
  const [image, setImage] = useState(ask.image ?? "");
  const [path, setPath] = useState(edit?.path ?? "");
  const [more, setMore] = useState(!!edit?.path);
  const [says, setSays] = useState<{ result: Pick<Result, "ok" | "title" | "message" | "code">; keep?: boolean } | null>(null);
  const [flow, setFlow] = useState<Flow | null>(null);
  const [asking, setAsking] = useState(false);
  const tokenInput = useRef<HTMLInputElement>(null);
  const hostInput = useRef<HTMLInputElement>(null);
  const userInput = useRef<HTMLInputElement>(null);
  const saveButton = useRef<HTMLButtonElement>(null);
  // An answer that comes after something else was typed is about another login: only the newest turn's counts.
  const turns = useRef(0);
  const turn = () => {
    setAsking(false);
    return ++turns.current;
  };
  // Opened for one registry or login: the first field to fill in has the focus, not the link in the text above.
  useEffect(() => {
    if (asked) (edit || user ? tokenInput : userInput).current?.focus({ preventScroll: true });
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once, on opening
  }, []);

  const connected = edit?.kind === "github";
  const docker = edit ? null : dockerConfigHosts(token);
  const place = places[at];
  if (!edit && !place)
    return (
      <EmptyState
        icon={ShieldCheck}
        title="You cannot add a login here"
        body={`Only people who manage ${listed(view.places.map((p) => (p.scope === "instance" ? "this Kild" : p.name)))} can. Ask one of them, and send them the image's name${ask.image ? `: ${ask.image}` : ""}.`}
      />
    );
  const where = edit ? { scope: edit.scope, scopeId: edit.scopeId } : { scope: place!.scope, scopeId: place!.scopeId };
  const canConnect = view.github && !docker && preset.id === "github" && hostOf(host) === "ghcr.io";
  const typed = <T,>(set: (v: T) => void) => (v: T) => {
    turn();
    set(v);
    setSays(null);
  };

  const choose = (p: Preset) => {
    turn();
    setPreset(p);
    setHost(p.host ?? "");
    setUser(p.user ?? "");
    setSays(null);
    setFlow(null);
    requestAnimationFrame(() => (p.host ? tokenInput : hostInput).current?.focus({ preventScroll: true }));
  };
  const body = (skipCheck?: boolean, pasted = token): RegistryLoginIn => ({
    ...where,
    token: pasted.trim(),
    ...(docker ? {} : { host: host.trim(), username: user.trim(), path: path.trim() || undefined, image: image.trim() || undefined }),
    skipCheck,
  });
  const failed = (e: unknown) => {
    const refused = e instanceof ApiError && e.code === "registry_check_failed";
    setSays({ result: { ok: false, code: "wrong_token", title: e instanceof ApiError ? e.message : "That did not work", message: (e instanceof ApiError && e.detail) || errText(e) }, keep: refused });
  };
  const check = async () => {
    const now = turn();
    try {
      const r = edit && !token.trim() && user.trim() === (edit.username ?? "") ? await registriesApi.checkSaved(edit.id, image.trim()) : await registriesApi.check(body());
      if (now === turns.current) setSays({ result: r });
      return r.ok;
    } catch (e) {
      if (now === turns.current) failed(e);
      return false;
    }
  };
  // A pasted token is checked at once.
  const tokenTyped = async (v: string, pasted: boolean) => {
    typed(setToken)(v);
    const now = turn();
    if (!pasted || !user.trim() || !host.trim() || !v.trim() || dockerConfigHosts(v)) return;
    setAsking(true);
    const r = await registriesApi.check(body(false, v)).catch(() => null); // the button says what went wrong
    if (now !== turns.current) return;
    setAsking(false);
    if (r) setSays({ result: r });
  };
  const save = async (skipCheck?: boolean) => {
    turn();
    setSays(null);
    try {
      if (edit) {
        await registriesApi.edit(edit.id, {
          ...(connected ? {} : { username: user.trim() === (edit.username ?? "") ? undefined : user.trim(), token: token.trim() || undefined, image: image.trim() || undefined, skipCheck }),
          path: path.trim() === (edit.path ?? "") ? undefined : path.trim(),
        });
        return onDone({ host: edit.host });
      }
      const r = await registriesApi.add(body(skipCheck));
      onDone({ host: r.login?.host ?? "", message: r.login?.check?.message, imported: r.imported });
    } catch (e) {
      failed(e);
    }
  };
  const connect = async () => {
    setSays(null);
    try {
      setFlow(await registriesApi.connect(where, { id: edit?.id, path: path.trim(), image: image.trim() }));
    } catch (e) {
      failed(e);
    }
  };
  const changed = edit ? !!token.trim() || user.trim() !== (edit.username ?? "") || path.trim() !== (edit.path ?? "") : !!token.trim();

  return (
    <form
      className="flex flex-col"
      onSubmit={(e) => {
        e.preventDefault();
        saveButton.current?.click(); // Enter is that button: one busy state, one request
      }}
    >
      {!edit && !ask.host && !ask.image && <Presets presets={view.presets} value={preset.id} onChange={choose} />}

      {(canConnect || connected) && (
        <div className="mb-5">
          {flow ? (
            <Connecting flow={flow} again={connect} onDone={(f) => onDone({ host: "ghcr.io", message: f.message })} />
          ) : (
            <div className="flex items-center gap-3 rounded-lg bg-surface-2 px-3.5 py-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
              <span className="min-w-0 flex-1 text-xs text-pretty text-fg-muted">
                <span className="block text-[13px] text-fg">{connected ? connectedAs(edit) : "Sign in with GitHub, no token needed"}</span>
                {connected ? (edit.ended ? health(edit).why : "Kild renews this sign-in by itself.") : "Kild may only read packages, and renews the sign-in by itself."}
              </span>
              <Button size="sm" variant={connected && !edit.ended ? "secondary" : "primary"} disabled={!view.github} title={view.github ? undefined : "Set registry.github.client_id to connect accounts"} onClick={connect}>
                <GitHubMark size={14} /> {connected ? "Connect again" : "Connect GitHub"}
              </Button>
            </div>
          )}
        </div>
      )}

      {!connected && (
        <>
          <p className="mb-3 text-xs text-pretty text-fg-muted">
            {canConnect && "Or use a token. "}
            {docker ? "This is a whole Docker config: every login in it is added, each for its own registry." : preset.need}{" "}
            {!docker && preset.tokenUrl && (
              <a href={preset.tokenUrl} target="_blank" rel="noopener noreferrer" className="k-ring inline-flex items-center gap-0.5 rounded-xs whitespace-nowrap text-accent hover:underline">
                {preset.id === "quay" ? "How to make one" : `Make one on ${preset.title}`} <ArrowUpRight size={11} aria-hidden />
              </a>
            )}
          </p>
          <Reveal show={!docker && !preset.host && !edit}>
            <Field label="Registry" htmlFor="k-reg-host" hint="As it stands in front of the image's name, with its port when it has one." className="pb-2">
              <Input id="k-reg-host" ref={hostInput} mono spellCheck={false} autoComplete="off" value={host} placeholder={preset.hostHint} onChange={(e) => typed(setHost)(e.target.value)} />
            </Field>
          </Reveal>
          <Reveal show={!docker}>
            <Field label={preset.userLabel} htmlFor="k-reg-user" hint={preset.userHint} className="pb-2">
              <Input id="k-reg-user" ref={userInput} spellCheck={false} autoComplete="off" value={user} onChange={(e) => typed(setUser)(e.target.value)} />
            </Field>
          </Reveal>
          <Field
            label={docker ? "Docker config" : preset.tokenLabel}
            htmlFor="k-reg-token"
            hint={asking ? `Asking ${hostOf(host)} about it…` : docker ? `Brings the ${docker.length === 1 ? "login" : `${docker.length} logins`} for ${listed(docker) || "no registry"}.` : edit ? `Leave it empty to keep the one there is${edit.hint ? ` (${edit.hint})` : ""}.` : "A whole ~/.docker/config.json works here too: it brings all of its logins."}
          >
            <Input id="k-reg-token" ref={tokenInput} type="password" mono spellCheck={false} autoComplete="new-password" data-1p-ignore value={token} placeholder={edit?.hint} onChange={(e) => void tokenTyped(e.target.value, (e.nativeEvent as InputEvent).inputType === "insertFromPaste")} />
          </Field>
        </>
      )}

      {!edit && (
        <div className="mt-2 flex flex-col gap-1.5">
          <span className="text-xs font-medium text-fg-muted">Used by</span>
          <Select aria-label="Used by" value={String(at)} onChange={(v) => setAt(Number(v))} disabled={places.length < 2 || !!flow} items={places.map((p, i) => ({ value: String(i), label: label(p) }))} />
          <span className="min-h-4 text-2xs leading-4 text-pretty text-fg-subtle">{where.scope === "project" ? "No other project can pull with it." : "Anybody who deploys there can pull what this login may read. For one project alone, open the settings from that project."}</span>
        </div>
      )}

      {!docker && (
        <div className="mt-3">
          <button type="button" aria-expanded={more} onClick={() => setMore((m) => !m)} className="k-ring inline-flex items-center gap-1 rounded-xs text-xs text-fg-muted transition-[color,scale] duration-150 ease-out hover:text-fg active:scale-[0.97]">
            <ChevronRight size={12} aria-hidden className={cn("transition-[rotate] duration-[calc(200ms*var(--k-dur,1))] ease-out", more && "rotate-90")} />
            More
          </button>
          <Reveal show={more}>
            <div className="flex flex-col gap-2 pt-3">
              {!connected && (
                <Field label="Try it on an image" htmlFor="k-reg-image" hint="The check then also says whether this login can read it.">
                  <Input id="k-reg-image" mono spellCheck={false} autoComplete="off" value={image} placeholder={`${hostOf(host) || "registry.example.com"}/acme/api:latest`} onChange={(e) => typed(setImage)(e.target.value)} />
                </Field>
              )}
              <Field label="Only for images under" htmlFor="k-reg-path" hint="For two logins at one registry. The longest path that fits is used. Empty: every image there.">
                <Input id="k-reg-path" mono spellCheck={false} autoComplete="off" value={path} placeholder="acme/private" onChange={(e) => typed(setPath)(e.target.value)} />
              </Field>
            </div>
          </Reveal>
        </div>
      )}

      <Reveal show={!!says}>
        <div className="pt-4">
          {says && (
            <Verdict
              tone={says.result.ok ? "ok" : says.result.code === "unreachable" || says.result.code === "rate_limited" ? "warn" : "bad"}
              title={says.result.title}
              action={
                says.keep && (
                  <Button size="xs" variant="ghost" className="-ml-2" onClick={() => save(true)}>
                    Save it without a check
                  </Button>
                )
              }
            >
              {says.result.message}
            </Verdict>
          )}
        </div>
      </Reveal>

      <div className="mt-5 flex items-center justify-end gap-2">
        {!docker && !connected && (
          <CheckButton icon={ShieldCheck} size="md" run={check}>
            Check
          </CheckButton>
        )}
        <Button ref={saveButton} variant={canConnect && !token ? "secondary" : "primary"} icon={edit ? undefined : Plus} disabled={!changed} onClick={() => save()}>
          {edit ? "Save" : docker ? `Add ${docker.length === 1 ? "it" : `all ${docker.length}`}` : "Add login"}
        </Button>
        <button type="submit" hidden aria-label="Save" />
      </div>
    </form>
  );
}

function Presets({ presets, value, onChange }: { presets: Preset[]; value: string; onChange(p: Preset): void }) {
  const spring = useSpring("bouncy");
  return (
    <div
      role="radiogroup"
      tabIndex={-1}
      aria-label="Registry"
      onKeyDown={(e) => rovingKeys(e, presets.map((p) => ({ value: p.id })), value, (id) => onChange(presets.find((p) => p.id === id)!))}
      className="mb-5 grid grid-cols-3 gap-1.5"
    >
      {presets.map((p) => {
        const on = p.id === value;
        return (
          <button
            key={p.id}
            type="button"
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- the APG radio-group pattern on buttons, like Segmented
            role="radio"
            aria-checked={on}
            tabIndex={on ? 0 : -1}
            onClick={() => onChange(p)}
            className={cn("k-ring relative flex h-9 min-w-0 items-center gap-2 rounded-md bg-surface-2 px-2.5 text-left text-xs shadow-[inset_0_0_0_1px_var(--color-line)] transition-[color,scale] duration-150 ease-out active:scale-[0.97]", on ? "text-fg" : "text-fg-muted hover:text-fg")}
          >
            {on && <motion.span layoutId="registry-preset" transition={spring} className="absolute inset-0 rounded-md bg-accent/10 shadow-[inset_0_0_0_1.5px_var(--color-accent)]" />}
            <span className="relative grid size-4 shrink-0 place-items-center">
              <RegistryIcon preset={p.id} size={14} strokeWidth={1.9} aria-hidden />
            </span>
            <span className="relative truncate">{p.title}</span>
          </button>
        );
      })}
    </div>
  );
}

/** GitHub's device sign-in: the code, the page it goes to, and what GitHub says. */
function Connecting({ flow: first, again, onDone }: { flow: Flow; again(): Promise<void>; onDone(f: Flow): void }) {
  const [flow, setFlow] = useState(first);
  const [seen, setSeen] = useState(first);
  if (seen !== first) {
    setSeen(first);
    setFlow(first);
  }
  const finish = useRef(onDone);
  useEffect(() => {
    finish.current = onDone;
  });
  useEffect(() => {
    if (flow.state === "connected") finish.current(flow);
    if (flow.state !== "waiting") return;
    let on = true;
    const t = setTimeout(() => {
      registriesApi.flow(flow.id).then(
        (f) => on && setFlow({ ...f }),
        // Kild itself did not answer: asked again, unless it says that this sign-in is over.
        (e: unknown) => on && setFlow((f) => (e instanceof ApiError && e.status === 404 ? { ...f, state: "failed", message: errText(e) } : { ...f })),
      );
    }, flow.intervalMs);
    return () => {
      on = false;
      clearTimeout(t);
    };
  }, [flow]);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const failed = flow.state === "failed";
  return (
    <AnimatePresence mode="popLayout" initial={false}>
      <motion.div key={failed ? "failed" : flow.id} initial={{ opacity: 0, scale: reduce ? 1 : 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, transition: { duration: 0.12 } }} transition={spring}>
        {failed ? (
          <Verdict tone="bad" title="GitHub is not connected" action={<Button size="xs" variant="ghost" icon={RotateCw} className="-ml-2" onClick={again}>Start again</Button>}>
            {flow.message}
          </Verdict>
        ) : (
          <div className="flex flex-col items-center gap-3 rounded-lg bg-surface-2 px-4 py-5 text-center shadow-[inset_0_0_0_1px_var(--color-line)]">
            <span className="text-xs text-fg-muted">Enter this code on GitHub:</span>
            <span className="flex items-center gap-1 pl-8">
              <output className="font-mono text-2xl font-medium tracking-[0.12em] text-fg select-all">{flow.userCode}</output>
              <CopyButton text={flow.userCode} what="the code" />
            </span>
            <Button
              variant="primary"
              iconRight={ArrowUpRight}
              onClick={() => {
                void copyText(flow.userCode, "the code");
                window.open(flow.verificationUrl, "_blank", "noopener");
              }}
            >
              Copy it and open GitHub
            </Button>
            <output className="flex items-center gap-1.5 text-2xs text-fg-subtle">
              <SpinnerFill size={11} /> Waiting for GitHub. The code works until {new Date(flow.expiresAt).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}.
            </output>
          </div>
        )}
      </motion.div>
    </AnimatePresence>
  );
}

function Finished({ done, ask, onClose }: { done: Done; ask: AskLogin; onClose(): void }) {
  const { imported: i } = done;
  const deploy = ask.deploy;
  const good = !i || i.added.length > 0 || i.kept.length > 0;
  return (
    <div className="k-rise flex flex-col gap-4">
      <Verdict tone={good ? "ok" : "bad"} title={!i ? `Kild signs in to ${done.host} now` : i.added.length ? `${i.added.length === 1 ? "One login" : `${i.added.length} logins`} added` : "No login was added"}>
        {i ? i.added.length > 0 && listed(i.added.map(loginName)) + "." : done.message}
      </Verdict>
      {i && <Lines title="Had a login here already, which stayed" lines={i.kept} />}
      {i && <Lines title="Not added" lines={i.skipped} />}
      {deploy && good && <p className="text-xs text-pretty text-fg-muted">The failed deployment does not start again by itself.</p>}
      <div className="flex justify-end gap-2">
        <Button variant={deploy && good ? "ghost" : "primary"} onClick={onClose}>
          Done
        </Button>
        {deploy && good && (
          <Button
            variant="primary"
            icon={RotateCw}
            onClick={async () => {
              try {
                await api.redeploy(deploy.resourceId);
                toast({ tone: "success", title: `Deploying ${deploy.name} again` });
                onClose();
              } catch (e) {
                toast({ tone: "danger", title: `Couldn't deploy ${deploy.name}`, description: errText(e) });
              }
            }}
          >
            Deploy {deploy.name} again
          </Button>
        )}
      </div>
    </div>
  );
}

function Lines({ title, lines }: { title: string; lines: string[] }): ReactNode {
  if (!lines.length) return null;
  return (
    <section className="flex flex-col gap-1.5">
      <h3 className="text-xs font-medium text-fg-muted">{title}</h3>
      <ul className="flex flex-col gap-1">
        {lines.map((l) => (
          <li key={l} className="flex gap-2 text-xs text-pretty text-fg-muted">
            <Package size={12} aria-hidden className="mt-0.5 shrink-0 text-fg-subtle" />
            <span className="min-w-0 break-words">{l}</span>
          </li>
        ))}
      </ul>
    </section>
  );
}
