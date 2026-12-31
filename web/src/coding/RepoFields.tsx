// Which repository a coding task works on, and from which branch (D469): two
// text fields with a list. The list has the repositories of every connected
// source that can open pull requests; free text and any URL still work, since
// the server finds the source of a host.
//
// Research: WAI-ARIA APG "Combobox" (list autocomplete, free text allowed);
// Vercel's and Railway's repository lists (yours and the last pushed first, a
// lock on private ones); GitHub's branch menu (the default branch first).
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Lock } from "lucide-react";
import { why } from "@/automations/logic";
import { NodeIcon } from "@/canvas/NodeIcon";
import type { SourceRepo } from "@/gen/api/types.gen";
import { useDebounced } from "@/lib/debounced";
import { useSetting } from "@/settings/store";
import { sources } from "@/sources/api";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Field } from "@/ui/input";
import { Tip } from "@/ui/tooltip";
import { findRepos, knownRepo, twoHosts } from "./logic";

const logo: Record<string, string> = { "g/github": "github", "g/gitlab": "gitlab", "g/gitea": "gitea" };
const keyOf = (r: SourceRepo) => `${r.instanceId} ${r.fullName}`;

export interface RepoValue {
  repository: string;
  /** The source it was picked from; typing takes it away. */
  source?: string;
  base: string;
}

/** The repositories a coding task can work on, and the one a value means. */
export function useRepo(projectId: string | undefined, v: RepoValue) {
  const list = useQuery({ queryKey: ["sources", "all", projectId], queryFn: () => sources.all(projectId!), enabled: !!projectId, staleTime: 15_000, retry: false });
  const all = (list.data?.items ?? []).filter((r) => r.pullRequests);
  return { list, all, repo: knownRepo(v.repository, all, v.source) };
}

/** A few words that say something went wrong; all of it on hover, on focus and for screen readers. */
function Warn({ children, more }: { children: string; more: string }) {
  return (
    <Tip content={more}>
      <button type="button" className="cursor-help rounded-sm text-left text-warning underline decoration-dotted underline-offset-2">
        {children}
        <span className="sr-only"> {more}</span>
      </button>
    </Tip>
  );
}

export function RepoFields({ projectId, value: v, onChange }: { projectId?: string; value: RepoValue; onChange(p: Partial<RepoValue>): void }) {
  const { list, all, repo } = useRepo(projectId, v);
  const byKey = new Map(all.map((r) => [keyOf(r), r]));
  const found = findRepos(v.repository, all, v.source);
  const max = useSetting("ui.sources.virtualize_after"); // so many rows a popup shows; the rest is found by typing
  const left = found.length - max;
  const problems = list.error ? [why(list.error)] : (list.data?.problems ?? []);

  return (
    <div className="grid gap-3 sm:grid-cols-[1fr_11rem]">
      <Field
        label="Repository"
        htmlFor="coding-repo"
        hint={
          problems.length ? (
            <Warn more={problems.join(" ")}>Some repositories are missing.</Warn>
          ) : list.data && !all.length ? (
            <>
              owner/name or a URL.{" "}
              <Link to="/settings" search={{ section: "sources.forge" }} className="text-accent hover:underline">
                Connect a source
              </Link>
            </>
          ) : (
            "Pick one, or paste its URL."
          )
        }
      >
        <AutocompleteInput
          id="coding-repo"
          placeholder="acme/web"
          maxLength={300}
          filtered
          loading={list.isLoading}
          value={v.repository}
          onChange={(repository) => {
            const next = knownRepo(repository, all);
            // Another repository pasted over this one: its branches are others.
            onChange({ repository, source: undefined, ...(repo && next && next !== repo && { base: "" }) });
          }}
          items={found.slice(0, max).map(keyOf)}
          text={(k) => byKey.get(k)?.fullName ?? k}
          onPick={(k) => {
            const r = byKey.get(k)!;
            onChange({ repository: r.fullName, source: r.instanceId, base: r === repo ? v.base : "" });
          }}
          label={(k) => <RepoRow r={byKey.get(k)} host={twoHosts(byKey.get(k), all)} />}
          foot={left > 0 && `${left.toLocaleString("en-US")} more: type to find them.`}
        />
      </Field>
      <BranchField projectId={projectId} repo={repo} value={v.base} onChange={(base) => onChange({ base })} />
    </div>
  );
}

function RepoRow({ r, host }: { r?: SourceRepo; host?: string }) {
  if (!r) return null;
  const cut = r.fullName.lastIndexOf("/") + 1;
  const svgl = logo[r.component];
  return (
    <span className="flex min-w-0 flex-1 items-center gap-2 font-sans text-[13px]">
      <NodeIcon icon={svgl ? { kind: "svgl", value: svgl } : { kind: "lucide", value: "git-branch" }} name={r.component} size={14} />
      <span className="min-w-0 truncate" title={r.description || r.fullName}>
        <span className="text-fg-subtle">{r.fullName.slice(0, cut)}</span>
        {r.fullName.slice(cut)}
      </span>
      {host && <span className="shrink-0 text-2xs text-fg-subtle">{host}</span>}
      {r.private && <Lock size={11} aria-label="private" className="ml-auto shrink-0 text-fg-subtle" />}
    </span>
  );
}

function BranchField({ projectId, repo, value, onChange }: { projectId?: string; repo?: SourceRepo; value: string; onChange(v: string): void }) {
  const ask = (q: string) => ({
    queryKey: ["sources", "branches", projectId, repo?.instanceId, repo?.fullName, q],
    queryFn: () => sources.branches({ projectId: projectId!, instanceId: repo!.instanceId, repository: repo!.fullName, q: q || undefined }),
    staleTime: 15_000,
    retry: false,
  });
  const first = useQuery({ ...ask(""), enabled: !!projectId && !!repo });
  const typed = useDebounced(value.trim(), useSetting("ui.sources.branch_search_delay"));
  const more = useQuery({
    ...ask(typed),
    enabled: !!repo && !!typed && !!first.data?.more,
    // While somebody types on: the names found so far, never those of another repository.
    placeholderData: (old, q) => (q?.queryKey[3] === repo?.instanceId && q?.queryKey[4] === repo?.fullName ? old : undefined),
  });
  const def = first.data?.defaultBranch || repo?.defaultBranch || "";
  const names = [...new Set([...(first.data?.names ?? []), ...(more.data?.names ?? [])])].toSorted((a, b) => Number(b === def) - Number(a === def));
  const q = value.trim().toLowerCase();
  const chosen = names.includes(value.trim());
  const error = first.error ?? more.error;
  return (
    <Field label="Base branch" htmlFor="coding-base" hint={error ? <Warn more={why(error)}>Could not read them.</Warn> : "Empty: the default."}>
      <AutocompleteInput
        id="coding-base"
        placeholder={def || "main"}
        maxLength={250}
        filtered
        loading={first.isLoading}
        value={value}
        onChange={onChange}
        items={chosen ? names : names.filter((n) => n.toLowerCase().includes(q))}
        label={(n) => (
          <>
            <span className="min-w-0 truncate" title={n}>
              {n}
            </span>
            {n === def && <span className="ml-auto shrink-0 pl-2 font-sans text-2xs text-fg-subtle">default</span>}
          </>
        )}
        foot={first.data?.more && "Type to find more."}
      />
    </Field>
  );
}
