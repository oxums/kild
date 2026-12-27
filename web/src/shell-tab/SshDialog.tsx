// SSH access to a service through Kild's gateway (core/sshgw). It leads with
// what most people came for, one line that opens a shell; the other uses sit
// behind tabs by what one wants to do (Railway leads with its CLI's shell,
// GitHub Codespaces has one way per tool). Below: how to log in and the
// host key to check once. Commands wrap instead of being cut off.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound, UserRoundPlus } from "lucide-react";
import { useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { CopyButton } from "@/panel/CopyButton";
import { AutoHeight, Swap } from "@/screens/authorize-parts";
import { SettingText } from "@/settings/SettingLink";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Disclosure } from "@/ui/disclosure";
import { Textarea } from "@/ui/input";
import { FitSegmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Truncated } from "@/ui/tooltip";
import { shellApi, type SshInfo } from "./api";
import { cliLink, cliShell, sshVariants, type SshVariants } from "./ssh";

type Kind = "service" | "sandbox";

export function SshDialog({ open, onOpenChange, resourceId, kind = "service", onShare }: { open: boolean; onOpenChange(o: boolean): void; resourceId: string; kind?: Kind; /** Opens Share terminal, where a guest can be let in. */ onShare?(): void }) {
  const q = useQuery({ queryKey: ["shell", "ssh", resourceId], queryFn: () => shellApi.ssh(resourceId), enabled: open });
  return (
    <Dialog open={open} onOpenChange={onOpenChange} title="SSH access" description={`Reach this ${kind} from your own terminal, editor or file manager.`}>
      {q.data ? (
        <Body info={q.data} kind={kind} resourceId={resourceId} onShare={onShare} />
      ) : q.isError ? (
        <div role="alert" className="flex items-start gap-3 rounded-lg bg-danger/10 px-3 py-2.5 text-danger">
          <p className="min-w-0 flex-1 text-pretty">{errText(q.error)}</p>
          <Button size="sm" onClick={() => q.refetch()}>
            Try again
          </Button>
        </div>
      ) : (
        <div className="flex flex-col gap-3" aria-busy>
          <Skeleton className="h-8 w-72" />
          <Skeleton className="h-28 w-full rounded-lg" />
          <Skeleton className="h-24 w-full rounded-lg" />
        </div>
      )}
    </Dialog>
  );
}

type Want = "shell" | "forward" | "files" | "editor";
const WANTS: { value: Want; label: string }[] = [
  { value: "shell", label: "Terminal" },
  { value: "forward", label: "Port forward" },
  { value: "files", label: "Copy files" },
  { value: "editor", label: "Editor" },
];

function Body({ info, kind, resourceId, onShare }: { info: SshInfo; kind: Kind; resourceId: string; onShare?(): void }) {
  const [want, setWant] = useState<Want>("shell");
  // A sandbox's working directory depends on its image: copy into the login user's home.
  const v = sshVariants(info, kind === "sandbox" ? "" : "/app/");
  const off = !info.listening && (
    <p role="alert" className="rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty text-warning shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]">
      <SettingText text={info.error ?? (info.enabled ? "The SSH gateway isn't listening yet." : "The SSH gateway is off. An admin can turn it on in Settings → Config (sshgw.enabled).")} />
    </p>
  );
  return (
    <div className="flex flex-col gap-4 text-[13px]">
      <FitSegmented aria-label="What to do" value={want} onChange={setWant} items={WANTS} />
      <AutoHeight>
        <Swap k={want}>
          <div className="flex flex-col gap-3">
            {want === "shell" && (
              <Command text={cliShell(resourceId)} what="the CLI command" lead>
                With the Kild CLI. It runs over HTTPS like this page, so no SSH port has to be open. The first run links this instance to your CLI through the browser (or run <Mono>{cliLink()}</Mono> once).
              </Command>
            )}
            {want !== "shell" && !v && !off && <p className="text-fg-muted">There is no ssh command for this {kind} yet. Try again in a moment.</p>}
            {off}
            {v && <Ways want={want} v={v} kind={kind} />}
          </div>
        </Swap>
      </AutoHeight>
      <Keys info={info} />
      <div className="flex flex-col gap-2.5 border-t border-line pt-3">
        <Disclosure label="Check the host key on the first connection">
          <p className="text-pretty text-fg-muted">The first time, ssh shows a fingerprint. It must be this one:</p>
          <Command text={info.fingerprint || "Not known yet: the SSH gateway has not started."} what="the fingerprint" plain />
          {info.knownHosts && (
            <>
              <p className="pt-1 text-pretty text-fg-muted">
                Or add this line to <Mono>~/.ssh/known_hosts</Mono> and ssh never asks:
              </p>
              <Command text={info.knownHosts} what="the known_hosts line" plain />
            </>
          )}
        </Disclosure>
        {onShare && (
          <p className="flex flex-wrap items-center gap-x-1.5 text-xs text-fg-subtle">
            For somebody without access: guests can't use ssh.
            <button type="button" onClick={onShare} className="k-ring inline-flex items-center gap-1 rounded-xs text-accent outline-none hover:underline">
              <UserRoundPlus size={12} aria-hidden />
              Share terminal
            </button>
          </p>
        )}
      </div>
    </div>
  );
}

function Ways({ want, v, kind }: { want: Want; v: SshVariants; kind: Kind }) {
  switch (want) {
    case "shell":
      return (
        <Command text={v.ssh} what="the ssh command">
          With plain ssh.
        </Command>
      );
    case "forward":
      return (
        <Command text={v.forward} what="the port-forward command" lead>
          Then open <Mono>localhost:8080</Mono> for the {kind}'s port 3000. Change both numbers to what you need.
        </Command>
      );
    case "files":
      return (
        <>
          <Command text={v.scp} what="the scp command" lead>
            Copies one file into the {kind}.
          </Command>
          <Command text={v.sftp} what="the sftp command">
            Browse, get and put files.
          </Command>
        </>
      );
    case "editor":
      return (
        <Command text={v.config} what="the ssh config entry" lead plain>
          Add it to <Mono>~/.ssh/config</Mono>. Then <Mono>ssh {v.alias}</Mono> works, and VS Code's Remote-SSH lists {v.alias} under Connect to Host.
        </Command>
      );
  }
}

const Mono = ({ children }: { children: ReactNode }) => <code className="font-mono text-[0.95em] break-words text-fg-muted">{children}</code>;

/** A command to copy, over what it does. plain: not something to run, so without the prompt. */
function Command({ text, what, lead, plain, children }: { text: string; what: string; lead?: boolean; plain?: boolean; children?: ReactNode }) {
  return (
    <div>
      <div className={cn("flex items-start gap-1 rounded-md bg-bg pr-1.5 shadow-[inset_0_0_0_1px_var(--color-line)]", lead ? "py-2.5 pl-3.5" : "py-1.5 pl-3")}>
        <code className={cn("min-w-0 flex-1 font-mono [overflow-wrap:anywhere] whitespace-pre-wrap text-fg", lead ? "text-[13px] leading-6" : "text-xs leading-6")}>
          {!plain && <span className="pr-2 text-fg-subtle select-none">$</span>}
          <span className="select-all">
            {plain
              ? text
              : text.split(" ").map((w, i) => (
                  // Whole words wrap: a line break inside "-p" reads as another command.
                  <span key={i}>
                    {i > 0 && " "}
                    <span className="inline-block max-w-full">{w}</span>
                  </span>
                ))}
          </span>
        </code>
        <CopyButton text={text} what={what} />
      </div>
      {children && <p className="mt-1.5 px-0.5 text-xs text-pretty text-fg-subtle">{children}</p>}
    </div>
  );
}

function Keys({ info }: { info: SshInfo }) {
  const qc = useQueryClient();
  const [draft, setDraft] = useState<string | null>(null);
  const save = useMutation({
    mutationFn: (text: string) => shellApi.setSshKeys(text),
    onSuccess: () => {
      setDraft(null);
      void qc.invalidateQueries({ queryKey: ["shell", "ssh"] });
    },
  });
  const err = save.error as (Error & { detail?: string }) | null;
  return (
    <section aria-labelledby="ssh-keys-h" className="border-t border-line pt-3">
      <div className="flex min-h-7 items-center justify-between gap-3">
        <h3 id="ssh-keys-h" className="font-medium text-fg">
          Your public keys
        </h3>
        {draft === null && (
          <Button size="sm" onClick={() => setDraft(info.keys.map((k) => k.line).join("\n"))}>
            {info.keys.length ? "Edit keys" : "Add a key"}
          </Button>
        )}
      </div>
      <p className="mt-0.5 text-xs text-pretty text-fg-subtle">ssh logs you in with one of them. Without a key, a Kild API token (Settings → API tokens) works as the password, handy for CI.</p>
      <AutoHeight>
        <Swap k={draft === null ? "list" : "edit"}>
          {draft === null ? (
            info.keys.length ? (
              <ul className="mt-2 flex flex-col gap-1">
                {info.keys.map((k) => (
                  <li key={k.line} className="flex items-center gap-2.5 rounded-md bg-surface-2 px-3 py-1.5 shadow-[0_0_0_1px_var(--color-line)]">
                    <KeyRound size={14} className="shrink-0 text-fg-subtle" aria-hidden />
                    <span className="min-w-0 flex-1">
                      <Truncated className="block text-[13px] text-fg">{k.comment || k.type}</Truncated>
                      <Truncated className="block font-mono text-2xs text-fg-subtle">{k.comment ? `${k.type} ${k.fingerprint}` : k.fingerprint}</Truncated>
                    </span>
                  </li>
                ))}
              </ul>
            ) : (
              <p className="mt-2 text-pretty text-fg-muted">
                None yet. Run <Mono>kild save-ssh-key</Mono> on your computer, or paste its <Mono>~/.ssh/id_ed25519.pub</Mono> here (make one with <Mono>ssh-keygen -t ed25519</Mono>).
              </p>
            )
          ) : (
            <form
              className="mt-2 flex flex-col gap-2"
              onSubmit={(e) => {
                e.preventDefault();
                if (!save.isPending) save.mutate(draft);
              }}
            >
              <Textarea aria-label="Public keys, one per line" value={draft} onChange={(e) => setDraft(e.target.value)} rows={4} spellCheck={false} placeholder="ssh-ed25519 AAAA… you@laptop" mono autoFocus />
              {err && (
                <p role="alert" className="text-pretty text-danger">
                  {err.message}
                  {err.detail ? `: ${err.detail}` : ""}
                </p>
              )}
              <div className="flex gap-2">
                <Button size="sm" variant="primary" onClick={() => save.mutateAsync(draft).catch(() => {})}>
                  Save keys
                </Button>
                <Button size="sm" variant="ghost" onClick={() => setDraft(null)}>
                  Cancel
                </Button>
              </div>
            </form>
          )}
        </Swap>
      </AutoHeight>
    </section>
  );
}
