// SSH access to a service through Kild's gateway (core/sshgw): the command to
// copy (plus port-forward, scp and sftp variants), the host key fingerprint to
// check on first connect, and your public keys. A Kild token also works as the
// password, for machines without a registered key.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound, ShieldCheck } from "lucide-react";
import { useState, type ReactNode } from "react";
import { CopyButton } from "@/panel/CopyButton";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Textarea } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { shellApi, type SshInfo } from "./api";
import { cliLink, cliShell, sshVariants } from "./ssh";

export function SshDialog({ open, onOpenChange, resourceId, kind = "service" }: { open: boolean; onOpenChange(o: boolean): void; resourceId: string; kind?: "service" | "sandbox" }) {
  const q = useQuery({ queryKey: ["shell", "ssh", resourceId], queryFn: () => shellApi.ssh(resourceId), enabled: open });
  return (
    <Dialog open={open} onOpenChange={onOpenChange} title="SSH access" description={`Reach this ${kind} from your own terminal, editor or file manager.`} size="lg">
      {q.data ? <Body info={q.data} kind={kind} resourceId={resourceId} /> : q.isError ? <p className="text-[13px] text-danger">{(q.error as Error).message}</p> : <Skeleton className="h-40 w-full" />}
    </Dialog>
  );
}

function Body({ info, kind, resourceId }: { info: SshInfo; kind: "service" | "sandbox"; resourceId: string }) {
  // A sandbox's working directory depends on its image: copy into the login user's home.
  const v = sshVariants(info, kind === "sandbox" ? "" : "/app/");
  return (
    <div className="flex flex-col gap-4 text-[13px]">
      <section className="flex flex-col gap-1.5">
        <Line
          label="Terminal through the Kild CLI"
          text={cliShell(resourceId)}
          what="the CLI command"
          hint={`Runs over HTTPS like this page, so no SSH port has to be open. The first run links this instance to your CLI through the browser (or run ${cliLink()} once).`}
        />
      </section>
      {!info.listening && (
        <div role="alert" className="rounded-md bg-warning/10 p-3 text-pretty text-warning shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]">
          {info.error ?? (info.enabled ? "The SSH gateway isn't listening yet." : "The SSH gateway is off. An admin can turn it on in Settings → Config (sshgw.enabled).")}
        </div>
      )}
      {v ? (
        <section className="flex flex-col gap-1.5">
          <Line label="Shell" text={v.ssh} what="the ssh command" />
          <Line label="Forward a port" text={v.forward} what="the port-forward command" hint={`Then open localhost:8080 for the ${kind}'s port 3000 (change both numbers).`} />
          <Line label="Copy a file" text={v.scp} what="the scp command" />
          <Line label="Browse files" text={v.sftp} what="the sftp command" />
          <div className="flex flex-col gap-0.5">
            <span className="flex items-center justify-between text-xs text-fg-subtle">
              ~/.ssh/config
              <CopyButton text={v.config} what="the ssh config entry" />
            </span>
            <pre className="overflow-x-auto rounded-sm bg-surface-2 px-2.5 py-2 font-mono text-[12px] leading-5 text-fg shadow-[0_0_0_1px_var(--color-line)] select-all">{v.config}</pre>
            <span className="text-xs text-pretty text-fg-subtle">
              Then <code className="font-mono">ssh {v.alias}</code> works, and VS Code's Remote-SSH lists {v.alias} under Connect to Host.
            </span>
          </div>
        </section>
      ) : null}
      <p className="text-pretty text-fg-muted">
        Log in with a key below, or with a Kild API token as the password (Settings → API tokens), handy for CI and machines without a key.
      </p>
      <section className="flex flex-col gap-1.5">
        <Heading icon={<ShieldCheck size={14} />}>Host key</Heading>
        <p className="text-fg-muted">On first connect ssh shows a fingerprint: it must match this one.</p>
        <Line text={info.fingerprint || "—"} what="the fingerprint" />
        {info.knownHosts && <Line label="known_hosts" text={info.knownHosts} what="the known_hosts line" />}
      </section>
      <Keys info={info} />
    </div>
  );
}

function Heading({ icon, children }: { icon: ReactNode; children: ReactNode }) {
  return (
    <h3 className="flex items-center gap-1.5 text-xs font-medium tracking-wide text-fg-subtle uppercase">
      {icon}
      {children}
    </h3>
  );
}

function Line({ label, text, what, hint }: { label?: string; text: string; what: string; hint?: string }) {
  return (
    <div className="flex flex-col gap-0.5">
      {label && <span className="text-xs text-fg-subtle">{label}</span>}
      <div className="flex h-8 items-center gap-1 rounded-sm bg-surface-2 pr-1 pl-2.5 shadow-[0_0_0_1px_var(--color-line)]">
        <code className="min-w-0 flex-1 truncate font-mono text-[12px] text-fg select-all" title={text}>
          {text}
        </code>
        <CopyButton text={text} what={what} />
      </div>
      {hint && <span className="text-xs text-fg-subtle">{hint}</span>}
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
    <section className="flex flex-col gap-1.5">
      <Heading icon={<KeyRound size={14} />}>Your public keys</Heading>
      {draft === null ? (
        <>
          {info.keys.length ? (
            <ul className="flex flex-col gap-1">
              {info.keys.map((k) => (
                <li key={k.line} className="flex h-8 items-center gap-2 rounded-sm bg-surface px-2.5">
                  <span className="font-mono text-[11px] text-fg-subtle">{k.type}</span>
                  <span className="min-w-0 flex-1 truncate font-mono text-[12px]">{k.fingerprint}</span>
                  <span className="truncate text-fg-muted">{k.comment}</span>
                </li>
              ))}
            </ul>
          ) : (
            <p className="text-fg-muted">
              None yet. Run <code className="font-mono">kild save-ssh-key</code> on your computer, or paste its <code className="font-mono">~/.ssh/id_ed25519.pub</code> here (make one with{" "}
              <code className="font-mono">ssh-keygen -t ed25519</code>).
            </p>
          )}
          <div>
            <Button size="sm" onClick={() => setDraft(info.keys.map((k) => k.line).join("\n"))}>
              {info.keys.length ? "Edit keys" : "Add a key"}
            </Button>
          </div>
        </>
      ) : (
        <form
          className="flex flex-col gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            if (!save.isPending) save.mutate(draft);
          }}
        >
          <Textarea
            aria-label="Public keys, one per line"
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            rows={4}
            spellCheck={false}
            placeholder="ssh-ed25519 AAAA… you@laptop"
            mono
          />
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
    </section>
  );
}
