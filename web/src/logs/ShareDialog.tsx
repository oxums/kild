// Confirmation before log lines are published to a paste service: what will
// be sent (lines, size, service, expiry), redaction on by default, then the
// link (copied at once) with an open button. Always asks, whatever
// ui.danger.skip_confirm says: publishing cannot be undone.
import { useQuery } from "@tanstack/react-query";
import { Check, Copy, ExternalLink, ShieldCheck } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { api } from "@/api/api";
import type { ShareProvider, ShareResult } from "@/api/api";
import { copyText } from "@/canvas/ops";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";

export interface ShareRequest {
  provider: ShareProvider;
  resourceId: string;
  text: string;
  lines: number;
  title: string;
}

export function ShareDialog({ req, onClose }: { req: ShareRequest | null; onClose: () => void }) {
  // Keep the content while the dialog animates out.
  const [shown, setShown] = useState(req);
  if (req && req !== shown) setShown(req);
  return (
    <Dialog
      open={!!req}
      onOpenChange={(o) => !o && onClose()}
      title={shown ? `Upload to ${shown.provider.name}?` : ""}
      description="Anyone with the link can read what you upload. It can't be taken back from here."
      size="sm"
    >
      {shown && <Body key={shown.text.length + shown.provider.id} req={shown} onClose={onClose} />}
    </Dialog>
  );
}

function Body({ req, onClose }: { req: ShareRequest; onClose: () => void }) {
  const [redact, setRedact] = useState(useSetting("ui.logs.redact_default"));
  const [result, setResult] = useState<ShareResult | null>(null);
  const [error, setError] = useState<string | null>(null);
  const spring = useSpring("bouncy");
  const size = new TextEncoder().encode(req.text).length;
  const tooBig = size > req.provider.maxBytes;
  // The server counts what redaction masks (it knows the environment's secret values).
  const dry = useQuery({
    queryKey: ["logs.share.dry", req.resourceId, req.provider.id, redact, req.text],
    queryFn: () => api.shareLogs(req.resourceId, { provider: req.provider.id, text: req.text, redact, dryRun: true }),
    enabled: redact && !tooBig,
    retry: false,
  });

  const upload = async () => {
    setError(null);
    try {
      const r = await api.shareLogs(req.resourceId, { provider: req.provider.id, text: req.text, title: req.title, redact });
      setResult(r);
      if (r.url) copyText(r.url, "link");
    } catch (e) {
      const err = e as { message?: string; detail?: string };
      setError([err.message, err.detail].filter(Boolean).join(": ") || "Upload failed");
    }
  };

  return (
    <div className="flex flex-col gap-4 px-5 pt-3 pb-5">
      <AnimatePresence mode="popLayout" initial={false}>
        {result?.url ? (
          <motion.div key="done" initial={{ opacity: 0, scale: 0.96 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="flex flex-col gap-3">
            <div className="flex items-center gap-2 text-[13px] text-live">
              <Check size={15} /> Uploaded, link copied.
            </div>
            <div className="flex items-center gap-1.5 rounded-md bg-bg/60 py-1 pr-1 pl-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
              <span className="min-w-0 flex-1 truncate font-mono text-xs select-all">{result.url}</span>
              <Button size="xs" variant="ghost" icon={Copy} onClick={() => copyText(result.url!, "link")}>
                Copy
              </Button>
              <Button size="xs" iconRight={ExternalLink} onClick={() => void window.open(result.url, "_blank", "noopener,noreferrer")}>
                Open
              </Button>
            </div>
            {result.truncated && <p className="text-xs text-warning">{req.provider.name} kept only part of the log: it was over the service's own size limit.</p>}
            <p className="text-xs text-fg-subtle">
              {result.lines.toLocaleString()} lines, {bytes(result.bytes)}
              {result.redactions ? `, ${result.redactions} secrets masked` : ""}. {result.expiry}.
            </p>
            <div className="flex justify-end">
              <Button size="sm" onClick={onClose}>
                Done
              </Button>
            </div>
          </motion.div>
        ) : (
          <motion.div key="ask" exit={{ opacity: 0, scale: 0.98 }} transition={spring} className="flex flex-col gap-4">
            <dl className="grid grid-cols-[auto_1fr] gap-x-6 gap-y-1.5 text-[13px]">
              <dt className="text-fg-subtle">Service</dt>
              <dd>{req.provider.name}</dd>
              <dt className="text-fg-subtle">Lines</dt>
              <dd className="tabular">{req.lines.toLocaleString()} (the lines shown, after filters)</dd>
              <dt className="text-fg-subtle">Size</dt>
              <dd className="tabular">
                {bytes(size)}
                {tooBig && <span className="text-crashed"> · over {req.provider.name}'s {bytes(req.provider.maxBytes)} limit; narrow the filters</span>}
              </dd>
              <dt className="text-fg-subtle">Expires</dt>
              <dd>{req.provider.expiry}</dd>
            </dl>
            <div className="flex items-start gap-3 rounded-md bg-surface-2/60 p-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
              <ShieldCheck size={16} className="mt-0.5 shrink-0 text-fg-muted" />
              <span className="min-w-0 flex-1">
                <label htmlFor="log-share-redact" className="block text-[13px] text-fg">
                  Redact secrets
                </label>
                <span className="block text-xs text-fg-subtle">
                  Masks this environment's secret variable values and common token patterns (bearer tokens, API keys, JWTs, passwords in URLs).
                </span>
                <span className="mt-1 block h-4 font-mono text-2xs text-fg-muted tabular">
                  {redact && !tooBig ? (dry.data ? `${dry.data.redactions} to mask` : dry.isError ? "Couldn't count" : "Counting…") : ""}
                </span>
              </span>
              <Switch id="log-share-redact" checked={redact} onCheckedChange={setRedact} />
            </div>
            {error && <p className="text-xs text-crashed">{error}</p>}
            <div className="flex justify-end gap-2">
              <Button size="sm" variant="ghost" onClick={onClose}>
                Cancel
              </Button>
              <Button size="sm" variant="primary" disabled={tooBig || !req.lines} onClick={upload}>
                Upload to {req.provider.name}
              </Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

/** Opens the upload confirmation for each provider; errors from the provider list surface as a disabled row. */
export function useShareProviders() {
  return useQuery({ queryKey: ["logs.share.providers"], queryFn: () => api.shareProviders() }).data;
}

export function noLines() {
  toast({ title: "Nothing to share", description: "No lines are shown with the current filters.", tone: "neutral" });
}
