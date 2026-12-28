// Run an instance's uptime checks from here: one probe token per project, made
// over there and pasted here. It can only read those checks and send back how
// they went, so this Kild needs no wider access for it.
import { ExternalLink } from "lucide-react";
import { useRef, useState } from "react";
import { errText } from "@/traces/http";
import { useOpenKey } from "@/traces/parts";
import { Button, buttonVariants } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Truncated } from "@/ui/tooltip";
import { peersApi, type PeerView } from "./api";
import * as ops from "./ops";
import { putPeer } from "./queries";

export function ChecksDialog({ view, onClose }: { view: PeerView | undefined; onClose(): void }) {
  const [last, setLast] = useState(view);
  if (view && view !== last) setLast(view);
  const key = useOpenKey(!!view);
  return last ? <Body key={key} v={last} open={!!view} onClose={onClose} /> : null;
}

function Body({ v, open, onClose }: { v: PeerView; open: boolean; onClose(): void }) {
  const [token, setToken] = useState("");
  const [error, setError] = useState("");
  const input = useRef<HTMLInputElement>(null);
  const save = async () => {
    if (!token.trim()) return setError("Paste the token it shows when you add a probe over there.");
    try {
      putPeer(await peersApi.addProbe(v.peer.id, token.trim()));
      setToken("");
    } catch (e) {
      setError(errText(e));
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Run the checks of ${v.peer.name} from here`}
      description="Its uptime checks then also run on this server, so you hear of it when only the way to it is broken."
      size="md"
      initialFocus={input}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Close
          </Button>
          <Button variant="primary" onClick={save}>
            Run them here
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <ol className="flex list-decimal flex-col gap-1.5 pl-5 text-xs text-pretty text-fg-muted">
          <li>Open a project on {v.peer.name}, then Monitors and Probes.</li>
          <li>Add a probe there and name it after this server.</li>
          <li>Copy the token it shows once, and paste it here.</li>
        </ol>
        <a href={ops.hrefThere(v.peer.url, [v])} target="_blank" rel="noreferrer noopener" className={buttonVariants({ size: "sm", className: "self-start" })}>
          <ExternalLink size={14} aria-hidden /> Open {v.peer.name}
        </a>
        <form
          onSubmit={(e) => {
            e.preventDefault();
            void save();
          }}
        >
          <Field label="Probe token" htmlFor="k-peer-probe" error={error} hint="It can only read the checks of that project and send back how they went. It is kept encrypted.">
            <Input id="k-peer-probe" ref={input} mono value={token} placeholder="kpr_…" maxLength={200} spellCheck={false} autoComplete="off" onChange={(e) => (setToken(e.target.value), setError(""))} />
          </Field>
        </form>
        {v.peer.probes.length > 0 && (
          <ul aria-label="Checks that run from here" className="overflow-hidden rounded-md shadow-[inset_0_0_0_1px_var(--color-line)]">
            {v.peer.probes.map((p) => (
              <li key={p.id} className="flex min-h-10 items-center gap-2 px-3 py-1.5 text-xs not-first:border-t not-first:border-line">
                <span className="min-w-0 flex-1">
                  <Truncated className="block text-fg">{p.name}</Truncated>
                  <span className={p.problem ? "text-danger" : "text-fg-subtle"}>{p.problem || `${p.checks} run from here${p.skipped ? `, ${p.skipped} may not` : ""}`}</span>
                </span>
                <Button size="xs" variant="ghost" onClick={() => ops.stopProbe(v, p)}>
                  Stop
                </Button>
              </li>
            ))}
          </ul>
        )}
      </div>
    </Dialog>
  );
}
