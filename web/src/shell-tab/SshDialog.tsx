// SSH access to a service through Kild's gateway (core/sshgw). It leads with
// what most people came for, one line that opens a shell; the other uses sit
// behind tabs by what one wants to do (Railway leads with its CLI's shell,
// GitHub Codespaces has one way per tool). Below: how to log in and the
// host key to check once. Commands wrap instead of being cut off. A few words
// say what each one is for; the sentence behind them is their tooltip (Say).
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound, UserRoundPlus } from "lucide-react";
import { useState, type ReactNode } from "react";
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
import { Say, Tip, Truncated } from "@/ui/tooltip";
import { shellApi, type SshInfo } from "./api";
import { cliShell, sshVariants, type SshVariants } from "./ssh";

type Kind = "service" | "sandbox";

export function SshDialog({ open, onOpenChange, resourceId, kind = "service", onShare }: { open: boolean; onOpenChange(o: boolean): void; resourceId: string; kind?: Kind; /** Opens Share terminal, where a guest can be let in. */ onShare?(): void }) {
  const q = useQuery({ queryKey: ["shell", "ssh", resourceId], queryFn: () => shellApi.ssh(resourceId), enabled: open });
  return (
    <Dialog open={open} onOpenChange={onOpenChange} title="SSH access">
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
              <Command label="Kild CLI" more="It runs over HTTPS like this page, so no SSH port has to be open. The first run signs your CLI in through the browser." text={cliShell(resourceId)} what="the CLI command" />
            )}
            {want !== "shell" && !v && !off && <p className="text-fg-muted">There is no ssh command for this {kind} yet. Try again in a moment.</p>}
            {off}
            {v && <Ways want={want} v={v} kind={kind} />}
          </div>
        </Swap>
      </AutoHeight>
      <Keys info={info} />
      <div className="relative border-t border-line pt-3">
        <Disclosure label="Host key fingerprint">
          <div className="flex flex-col gap-2.5 pt-1">
            <Command label="The first time, ssh asks whether this is right" text={info.fingerprint || "Not known yet: the SSH gateway has not started."} what="the fingerprint" plain />
            {info.knownHosts && (
              <Command
                label={
                  <>
                    Or add this to <Mono>~/.ssh/known_hosts</Mono>, and it never asks
                  </>
                }
                text={info.knownHosts}
                what="the known_hosts line"
                plain
              />
            )}
          </div>
        </Disclosure>
        {onShare && (
          <Tip content="For somebody without access. Guests can't use ssh.">
            <button type="button" onClick={onShare} className="k-ring absolute top-3 right-0 inline-flex items-center gap-1 rounded-xs text-xs text-accent outline-none hover:underline">
              <UserRoundPlus size={12} aria-hidden />
              Share terminal
              <span className="sr-only">. For somebody without access. Guests can't use ssh.</span>
            </button>
          </Tip>
        )}
      </div>
    </div>
  );
}

function Ways({ want, v, kind }: { want: Want; v: SshVariants; kind: Kind }) {
  switch (want) {
    case "shell":
      return <Command label="ssh" more="It logs in with one of your keys below, or asks for a password: that is a Kild API token." text={v.ssh} what="the ssh command" />;
    case "forward":
      return (
        <Command
          label={
            <>
              Your <Mono>localhost:8080</Mono> opens its port 3000
            </>
          }
          more={`While it runs. Change both numbers to the ports you need: 3000 is the ${kind}'s.`}
          text={v.forward}
          what="the port-forward command"
        />
      );
    case "files":
      return (
        <>
          <Command label="One file" more={`Copies file.txt from your computer into the ${kind}. Swap the two ends to copy it back.`} text={v.scp} what="the scp command" />
          <Command label="Browse files" more="Look around with ls and cd, fetch with get, send with put." text={v.sftp} what="the sftp command" />
        </>
      );
    case "editor":
      return (
        <Command
          label={
            <>
              Add this to <Mono>~/.ssh/config</Mono>
            </>
          }
          more={`Then ssh ${v.alias} works, and VS Code's Remote-SSH lists it under Connect to Host.`}
          text={v.config}
          what="the ssh config entry"
          plain
        />
      );
  }
}

const Mono = ({ children }: { children: ReactNode }) => <code className="font-mono text-[0.95em] break-words text-fg-muted">{children}</code>;

/** A command to copy, under what it is for. plain: not something to run, so without the prompt. */
function Command({ label, more, text, what, plain }: { label: ReactNode; more?: string; text: string; what: string; plain?: boolean }) {
  return (
    <div>
      <div className="mb-1 flex px-0.5 text-xs text-fg-muted">{more ? <Say more={more}>{label}</Say> : <span className="min-w-0">{label}</span>}</div>
      <div className="flex items-start gap-1 rounded-md bg-bg py-1.5 pr-1.5 pl-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <code className="min-w-0 flex-1 font-mono text-xs leading-6 [overflow-wrap:anywhere] whitespace-pre-wrap text-fg">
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
        <h3 id="ssh-keys-h" className="flex min-w-0 font-medium text-fg">
          <Say more="ssh logs you in with one of them. Without a key, a Kild API token (Settings → API tokens) works as the password, handy for CI.">Your public keys</Say>
        </h3>
        {draft === null && (
          <Button size="sm" onClick={() => setDraft(info.keys.map((k) => k.line).join("\n"))}>
            {info.keys.length ? "Edit keys" : "Add a key"}
          </Button>
        )}
      </div>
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
              <p className="mt-1 text-xs text-pretty text-fg-subtle">
                None yet. Run <Mono>kild save-ssh-key</Mono> on your computer, or add one here.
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
              <Textarea aria-label="Public keys, one per line" value={draft} onChange={(e) => setDraft(e.target.value)} rows={4} spellCheck={false} placeholder={"ssh-ed25519 AAAA… you@laptop\n\nIt is in ~/.ssh/id_ed25519.pub.\nNone there? ssh-keygen -t ed25519 makes one."} mono autoFocus />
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
