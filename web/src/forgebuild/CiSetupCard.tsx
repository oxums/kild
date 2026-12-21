// How to set up a GitLab CI or Forgejo Actions build, under the Build fields
// when the builder is "gitlab" or "forgejo": the token with its exact scopes
// (and a link to the page that makes it), where the token goes, and a CI file
// that keeps the app where the builder looks. Every value is copyable.
// It folds in with a spring below the builder picker, so the picker never moves.
import { ArrowUpRight } from "lucide-react";
import type { ReactNode } from "react";
import { DocsLink, Reveal, SchemaIcon } from "@/forms/widgets/common";
import { CopyButton, copyText } from "@/panel/CopyButton";
import { ciSnippet, tokenSetup, type CiForge } from "./logic";

const FORGE: Record<CiForge, { name: string; icon: string; component: string }> = {
  gitlab: { name: "GitLab CI", icon: "svgl:gitlab", component: "b/gl" },
  forgejo: { name: "Forgejo Actions", icon: "svgl:gitea", component: "b/fj" },
};

const DOCS = "07-build-and-source.md#bgl-and-bfj-deploy-what-gitlab-ci-or-forgejo-actions-built";

export function CiSetupCard({ builder, value }: { builder: unknown; value: Record<string, unknown> }) {
  const forge = builder === "gitlab" || builder === "forgejo" ? builder : undefined;
  return (
    <Reveal show={!!forge}>
      {forge && <Card forge={forge} value={value} />}
    </Reveal>
  );
}

const str = (v: unknown) => (typeof v === "string" ? v : undefined);

function Card({ forge, value }: { forge: CiForge; value: Record<string, unknown> }) {
  const f = FORGE[forge];
  const t = tokenSetup(forge, str(value.repo));
  const snip = ciSnippet(forge, { job: str(value.glJob), workflow: str(value.ghWorkflow), artifact: str(value.ghArtifact), executable: str(value.ghExecutable) });
  return (
    <div className="mt-1 flex flex-col gap-3 rounded-md bg-surface-2 p-3 text-xs leading-[18px] text-fg-muted">
      <div className="flex items-center gap-2">
        <SchemaIcon name={f.icon} size={14} />
        <span className="font-medium text-fg">Set up {f.name}</span>
        <span className="flex-1" />
        <DocsLink href={DOCS} />
      </div>
      <Step n={1}>
        {forge === "gitlab" ? "Make a project access token with the " : "Make an access token with the "}
        <Chip text={t.scopes.join(", ")} />
        {t.role && (
          <>
            {" "}scope and at least the <Chip text={t.role} /> role
          </>
        )}
        {!t.role && " scope"}. Cancelling the pipeline when you abort a deploy needs <Chip text={t.cancelScopes.join(" and ")} /> instead.
        {t.page && (
          <span className="mt-1 flex items-center gap-1">
            <a href={t.page} target="_blank" rel="noreferrer" className="inline-flex min-w-0 items-center gap-0.5 truncate font-mono text-2xs text-accent hover:underline">
              <span className="truncate">{t.page}</span>
              <ArrowUpRight aria-hidden size={11} className="shrink-0" />
            </a>
            <CopyButton text={t.page} what="the token page link" />
          </span>
        )}
      </Step>
      <Step n={2}>
        Use it as the repository's access token (Source), or set it as <Chip text="token" /> on the <Chip text={f.component} /> component in Setup › Components. A self-hosted
        server with its own certificate authority also needs <Chip text="caCert" /> there.
      </Step>
      <Step n={3}>
        Have CI keep the app as an artifact. A run that fails skips the deploy; Kild waits for runs still going.
        <div className="relative mt-1.5 rounded-sm bg-bg/60">
          <div className="flex items-center justify-between px-2 pt-1 font-mono text-2xs text-fg-subtle">
            {snip.path}
            <CopyButton text={snip.text} what={snip.path} />
          </div>
          <pre className="overflow-x-auto px-2 pb-2 font-mono text-2xs leading-4 text-fg select-text">{snip.text}</pre>
        </div>
      </Step>
      {forge === "forgejo" && (
        <p className="text-fg-subtle">
          Needs Forgejo 16 or Gitea 1.25 and later. Forgejo builds are in beta: an admin turns them on with <Chip text="builders.fj.enabled" />.
        </p>
      )}
    </div>
  );
}

function Step({ n, children }: { n: number; children: ReactNode }) {
  return (
    <div className="flex gap-2">
      <span aria-hidden className="grid size-4 shrink-0 place-items-center rounded-full bg-tint/10 text-[10px] font-medium text-fg-subtle tabular">
        {n}
      </span>
      <div className="min-w-0 flex-1 text-pretty">{children}</div>
    </div>
  );
}

/** A value to type somewhere: monospace, click to copy. */
function Chip({ text }: { text: string }) {
  return (
    <button
      type="button"
      title="Copy"
      onClick={() => void copyText(text, text)}
      className="rounded-xs bg-tint/8 px-1 font-mono text-2xs text-fg transition-[background-color,scale] hover:bg-tint/14 active:scale-95"
    >
      {text}
    </button>
  );
}
