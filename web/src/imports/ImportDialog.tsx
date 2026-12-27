// Import a Railway, Heroku or CapRover project, or a Spin application (SpinImport.tsx): fill in what the platform
// gives you, preview what Kild would stage (and the report of what it can't
// map, with the fix for each), then stage it in your draft. Nothing deploys
// until the changeset is applied, so staging needs no confirmation.
import { useQuery } from "@tanstack/react-query";
import { AlertTriangle, ArrowRight, Boxes, Check, Code2, Database, Download, FileDown, GitBranch, Globe, Info, Package } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { ApiError } from "@/api/api";
import { projectsQuery, qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { DocsLink } from "@/forms/widgets/common";
import { useSpring } from "@/lib/motion";
import { cn } from "@/lib/cn";
import { CopyButton } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { useContextMenu } from "@/ui/context-menu";
import { importsApi, type ImportFrom, type ImportInput, type ImportPreview, type ImportReport, type PlanResource } from "./api";
import { downloadFailures, failureItems, failuresText, notesOf, reportOf, stagedToast, withRefusal } from "./failures";
import { canRead, emptySource, missing, skipped, spinApi, spinBody, summary, toggled, valuesFor, type SpinPreview } from "./spin";
import { SpinForm, SpinPreviewView } from "./SpinImport";

const FROM: { value: ImportFrom | "spin"; label: string; blurb: string }[] = [
  { value: "railway", label: "Railway", blurb: "Reads the project over Railway's API with a token you paste (used once, never stored), or a railway.json." },
  { value: "heroku", label: "Heroku", blurb: "From app.json, the Procfile and the app's config vars (heroku config --json). Add-on databases become Kild databases." },
  { value: "caprover", label: "CapRover", blurb: "A captain-definition, or a one-click app (v4 YAML)." },
  { value: "spin", label: "Spin app", blurb: "Reads spin.toml: each component becomes a WebAssembly function. Import it again to update what the last import made." },
];

const SPIN_GUIDE = "../site/src/content/docs/guides/webassembly-functions.mdx";

type Fields = Record<string, string>;

function inputOf(from: ImportFrom, f: Fields): ImportInput {
  if (from === "railway")
    return { from, railway: { token: f.token, projectId: f.projectId, environment: f.environment, config: f.config, name: f.name, repository: f.repository } };
  if (from === "heroku") return { from, heroku: { appJson: f.appJson, procfile: f.procfile, configVars: f.configVars, repository: f.repository, branch: f.branch } };
  return { from, caprover: { definition: f.definition ?? "", appName: f.appName, repository: f.repository, branch: f.branch } };
}

export function ImportDialog({ open, onOpenChange, envId: initialEnv }: { open: boolean; onOpenChange(o: boolean): void; envId?: string }) {
  const [from, setFrom] = useState<ImportFrom | "spin">("railway");
  const [fields, setFields] = useState<Fields>({});
  const [envId, setEnvId] = useState(initialEnv ?? "");
  const [preview, setPreview] = useState<ImportPreview | null>(null);
  const [skip, setSkip] = useState<string[]>([]);
  const [error, setError] = useState("");
  const [refused, setRefused] = useState(""); // why the last staging of this preview was turned down
  const [spin, setSpin] = useState(emptySource);
  const [spinPlan, setSpinPlan] = useState<SpinPreview | null>(null);
  const [values, setValues] = useState<Record<string, string>>({});
  const [reading, setReading] = useState(false);
  const reads = useRef(0);
  const alert = useRef<HTMLParagraphElement>(null);
  const spring = useSpring("snappy");
  const projects = useQuery(projectsQuery).data;
  const set = (k: string) => (e: { target: { value: string } }) => setFields((f) => ({ ...f, [k]: e.target.value }));
  const envItems = (projects?.environments ?? []).map((e) => ({ value: e.id, label: `${projects?.projects.find((p) => p.id === e.projectId)?.name ?? "?"} · ${e.name}` }));

  const report = spinPlan ? withRefusal(spinPlan.report, refused) : preview ? withRefusal(reportOf(preview, skip), refused) : null;

  /** skip undefined: as at the last import. */
  const readSpin = async (skip?: string[]) => {
    const turn = ++reads.current;
    setError("");
    setRefused("");
    setReading(true);
    try {
      const p = await spinApi.preview(spinBody(envId, spin, spinPlan ? valuesFor(spinPlan, values) : {}, skip));
      if (turn !== reads.current) return;
      setValues((v) => valuesFor(p, v));
      setSpinPlan(p);
    } catch (e) {
      if (turn === reads.current) setError(errorText(e));
    } finally {
      if (turn === reads.current) setReading(false);
    }
  };
  const leaveSpin = () => {
    reads.current++; // an answer that is still under way would bring the preview back
    setReading(false);
    setSpinPlan(null);
    setError("");
  };
  const importSpin = async () => {
    if (!spinPlan) return;
    const skip = skipped(spinPlan);
    try {
      const done = await spinApi.apply(spinBody(envId, spin, valuesFor(spinPlan, values), skip), spinPlan.planHash);
      await queryClient.invalidateQueries({ queryKey: qk.env(envId) });
      stagedToast(`Staged ${spinPlan.app}: ${summary(spinPlan, values)}`, "It is in your draft. Review the changeset and apply it to deploy.", done.report);
      onOpenChange(false);
      setSpinPlan(null);
      setValues({});
    } catch (e) {
      if (e instanceof ApiError && e.code === "import_changed") await readSpin(skip); // show what it is now, then say why
      else setRefused(errorText(e));
      setError(errorText(e));
    }
  };

  const run = async () => {
    if (from === "spin") return readSpin();
    setError("");
    setRefused("");
    try {
      setPreview(await importsApi.preview(envId, inputOf(from, fields)));
      setSkip([]);
    } catch (e) {
      setError(errorText(e));
    }
  };
  const stage = async () => {
    if (!preview) return;
    try {
      const out = await importsApi.stage(envId, preview.result, skip);
      await queryClient.invalidateQueries({ queryKey: qk.env(envId) });
      stagedToast(`Staged ${Object.keys(out.ids).length} resources`, "They are in your draft. Review the changeset and apply it to deploy.", reportOf(preview, skip));
      onOpenChange(false);
      setPreview(null);
    } catch (e) {
      setRefused(errorText(e));
      setError(errorText(e));
    }
  };

  const f = (k: string, label: string, hint?: string, opts: { area?: boolean; secret?: boolean; placeholder?: string } = {}) => (
    <Field label={label} hint={hint} htmlFor={`imp-${k}`}>
      {opts.area ? (
        <Textarea id={`imp-${k}`} mono value={fields[k] ?? ""} onChange={set(k)} placeholder={opts.placeholder} className="max-h-48" />
      ) : (
        <Input id={`imp-${k}`} type={opts.secret ? "password" : "text"} autoComplete="off" value={fields[k] ?? ""} onChange={set(k)} placeholder={opts.placeholder} />
      )}
    </Field>
  );

  // At the start of the footer: it moves nothing when it comes, and stays in view while the list scrolls.
  const failuresButton = !!report?.failed.length && (
    <Button variant="ghost" icon={FileDown} className="mr-auto -ml-3" onClick={() => downloadFailures(report)}>
      {/* On a phone the whole label would wrap the footer. */}
      <span className="sm:hidden" aria-hidden>
        Failures
      </span>
      <span className="max-sm:sr-only">Download failures</span>
    </Button>
  );

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      size="lg"
      title="Import a project"
      description="See what it becomes in Kild, then stage it in your draft. Nothing is applied automatically."
      footer={
        spinPlan ? (
          <>
            {failuresButton}
            <Button variant="ghost" onClick={leaveSpin}>
              Back
            </Button>
            <Button variant="primary" icon={Download} disabled={reading || !summary(spinPlan, values) || missing(spinPlan, values).length > 0} aria-describedby="spin-summary" onClick={importSpin}>
              Stage in draft
            </Button>
          </>
        ) : preview ? (
          <>
            {failuresButton}
            <Button variant="ghost" onClick={() => setPreview(null)}>
              Back
            </Button>
            <Button variant="primary" icon={Download} disabled={preview.plan.resources.length === skip.length} onClick={stage}>
              Stage {preview.plan.resources.length - skip.length} in draft
            </Button>
          </>
        ) : (
          <Button variant="primary" iconRight={ArrowRight} disabled={!envId || (from === "spin" && !canRead(spin))} onClick={run}>
            Preview
          </Button>
        )
      }
    >
      <AnimatePresence mode="popLayout" initial={false}>
        {spinPlan ? (
          <motion.div key="spin" initial={{ opacity: 0, x: 12 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0, x: 12 }} transition={spring} className="flex flex-col gap-3">
            <output id="spin-summary" className="block min-h-4 text-xs text-fg-muted">
              <b className="font-medium text-fg">{spinPlan.app}</b> ·{" "}
              {missing(spinPlan, values).length ? `Fill in ${missing(spinPlan, values).join(", ")} to import it` : summary(spinPlan, values) || "Nothing to stage: it is all here already, left out, or cannot run"}
            </output>
            <SpinPreviewView p={spinPlan} report={report!} values={values} busy={reading} onValue={(k, v) => setValues((all) => ({ ...all, [k]: v }))} onToggle={(key) => readSpin(toggled(skipped(spinPlan), key))} />
          </motion.div>
        ) : preview ? (
          <motion.div key="preview" initial={{ opacity: 0, x: 12 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0, x: 12 }} transition={spring}>
            <PreviewView p={preview} report={report!} skip={skip} onSkip={setSkip} />
          </motion.div>
        ) : (
          <motion.div key="form" initial={{ opacity: 0, x: -12 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0, x: -12 }} transition={spring} className="flex flex-col gap-3">
            <div className="flex flex-wrap items-center gap-3">
              <Segmented aria-label="Platform" value={from} onChange={(v) => (setFrom(v), setError(""))} items={FROM.map(({ value, label }) => ({ value, label }))} />
              <Select aria-label="Environment" className="min-w-56 flex-1" placeholder="Into environment…" value={envId || null} onChange={setEnvId} items={envItems} />
            </div>
            <p className="text-xs text-fg-muted">
              {FROM.find((x) => x.value === from)?.blurb}
              {from === "spin" && <> <DocsLink href={`${SPIN_GUIDE}#import-a-spin-app`}>What comes along</DocsLink></>}
            </p>
            {from === "spin" && <SpinForm value={spin} onChange={setSpin} />}
            {from === "railway" && (
              <>
                <div className="grid grid-cols-2 gap-3">
                  {f("token", "Token", "railway.com/account/tokens: an account or project token.", { secret: true })}
                  {f("projectId", "Project id", "Project Settings › General.")}
                </div>
                {f("environment", "Environment", "Name or id.", { placeholder: "production" })}
                <details className="text-xs text-fg-muted">
                  <summary className="cursor-pointer select-none">No token? Paste a railway.json instead</summary>
                  <div className="mt-2 flex flex-col gap-3">
                    {f("config", "railway.json or railway.toml", undefined, { area: true })}
                    <div className="grid grid-cols-2 gap-3">
                      {f("name", "Service name", undefined, { placeholder: "app" })}
                      {f("repository", "Repository", "https URL or owner/name.")}
                    </div>
                  </div>
                </details>
              </>
            )}
            {from === "heroku" && (
              <>
                {f("appJson", "app.json", undefined, { area: true })}
                {f("procfile", "Procfile", undefined, { area: true, placeholder: "web: npm start" })}
                {f("configVars", "Config vars", "heroku config --json, or KEY=value lines.", { area: true })}
                <div className="grid grid-cols-2 gap-3">
                  {f("repository", "Repository", "Empty: app.json's repository.")}
                  {f("branch", "Branch", undefined, { placeholder: "main" })}
                </div>
              </>
            )}
            {from === "caprover" && (
              <>
                {f("definition", "captain-definition or one-click app", undefined, { area: true })}
                <div className="grid grid-cols-3 gap-3">
                  {f("appName", "App name", undefined, { placeholder: "app" })}
                  {f("repository", "Repository", "captain-definition builds from it.")}
                  {f("branch", "Branch")}
                </div>
              </>
            )}
          </motion.div>
        )}
      </AnimatePresence>
      <AnimatePresence initial={false}>
        {error && (
          <motion.p
            key={error}
            ref={alert}
            // It is the last thing in a list that scrolls, and the button that caused it is not.
            onAnimationComplete={() => alert.current?.scrollIntoView({ block: "nearest", behavior: "smooth" })}
            initial={{ opacity: 0, height: 0 }}
            animate={{ opacity: 1, height: "auto" }}
            exit={{ opacity: 0, height: 0 }}
            transition={spring}
            role="alert"
            className="mt-3 flex scroll-mb-4 gap-1.5 overflow-hidden text-xs text-danger"
          >
            <AlertTriangle size={13} className="mt-0.5 shrink-0" aria-hidden />
            <span className="min-w-0 break-words">
              {error}
              {from === "spin" && <> <DocsLink href={`${SPIN_GUIDE}#importing-a-spin-app`}>Troubleshooting</DocsLink></>}
            </span>
          </motion.p>
        )}
      </AnimatePresence>
    </Dialog>
  );
}

function PreviewView({ p, report, skip, onSkip }: { p: ImportPreview; report: ImportReport; skip: string[]; onSkip(s: string[]): void }) {
  const [showSource, setShowSource] = useState(false);
  const notes = notesOf(p);
  const menu = useContextMenu(() => failureItems(report));
  return (
    <div className="flex flex-col gap-4">
      <section>
        <h3 className="mb-1.5 text-xs font-medium text-fg-muted">What it stages</h3>
        <ul className="flex flex-col divide-y divide-line rounded-md shadow-[0_0_0_1px_var(--color-line)]">
          {p.plan.resources.map((r) => (
            <ResourceRow key={r.key} r={r} skipped={skip.includes(r.key)} toggle={() => onSkip(skip.includes(r.key) ? skip.filter((k) => k !== r.key) : [...skip, r.key])} />
          ))}
        </ul>
      </section>
      {p.result.unmapped.length > 0 && (
        <section onContextMenu={menu}>
          <h3 className="mb-1.5 flex items-center gap-1.5 text-xs font-medium text-warning">
            <AlertTriangle size={12} aria-hidden /> Not carried over ({p.result.unmapped.length})
            <CopyButton text={failuresText(report)} what="the failures as text" className="-my-1 ml-auto" />
          </h3>
          <ul className="flex flex-col gap-2">
            {p.result.unmapped.map((u, i) => (
              <li key={i} className="rounded-md bg-warning/8 px-3 py-2 text-xs">
                <b className="font-medium text-fg">{u.item}</b>
                <p className="mt-0.5 text-fg-muted">{u.why}</p>
              </li>
            ))}
          </ul>
        </section>
      )}
      {notes.length > 0 && (
        <section>
          <h3 className="mb-1.5 flex items-center gap-1.5 text-xs font-medium text-fg-muted">
            <Info size={12} aria-hidden /> Notes
          </h3>
          <ul className="list-disc pl-5 text-xs text-fg-muted">
            {notes.map((n, i) => (
              <li key={i}>{n}</li>
            ))}
          </ul>
        </section>
      )}
      <button type="button" onClick={() => setShowSource((s) => !s)} className="flex items-center gap-1.5 self-start text-xs text-accent hover:underline">
        <Code2 size={12} aria-hidden /> {showSource ? "Hide" : "Show"} the template
      </button>
      {showSource && <pre className="max-h-64 overflow-auto rounded-md bg-surface-2 p-3 font-mono text-[11px] leading-4 text-fg-muted">{p.result.source}</pre>}
    </div>
  );
}

function ResourceRow({ r, skipped, toggle }: { r: PlanResource; skipped: boolean; toggle(): void }) {
  const Icon = r.kind === "database" ? Database : r.kind === "volume" ? Package : Boxes;
  const menu = useContextMenu(() => [{ kind: "item", label: skipped ? "Include" : "Leave out", icon: skipped ? Check : undefined, onSelect: toggle }]);
  return (
    <li>
      <div onContextMenu={menu} className={cn("flex h-9 items-center gap-2.5 px-3 text-[13px] transition-opacity duration-150", skipped && "opacity-45")}>
      <Icon size={14} className="shrink-0 text-fg-subtle" aria-hidden />
      <span className={cn("truncate text-fg", skipped && "line-through")}>{r.name}</span>
      <span className="truncate font-mono text-[11px] text-fg-faint">{r.git ? r.git.repo : r.image}</span>
      {r.git && <GitBranch size={12} className="shrink-0 text-fg-faint" aria-label="Built from git" />}
      {r.domains?.length ? <Globe size={12} className="shrink-0 text-fg-faint" aria-label="Public domain" /> : null}
      {r.kind !== "volume" && (
        <Button size="xs" variant="ghost" className="ml-auto" onClick={toggle}>
          {skipped ? "Include" : "Leave out"}
        </Button>
      )}
      </div>
    </li>
  );
}
