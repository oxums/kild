// Share a service for a while (D199): a small dialog in the spirit of Vercel's
// Share popover and ngrok's one-command links. Lifetime presets with a custom
// value inside share.max_lifetime, then optional password, visitor limit,
// note and, for services with several web ports, the port. On success the
// link is copied, toasted and shown with a copy button; the server's
// what / why / fix shows inline when it refuses.
// References: Vercel shareable links, Dropbox link expiry, Primer's copy
// pattern (check in place, polite live region).
import { useQueryClient } from "@tanstack/react-query";
import { Check, ExternalLink, Link2, Share2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { useResource } from "@/api/queries";
import type { Resource } from "@/api/types";
import { ErrorNote } from "@/envs/parts";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { toast } from "@/ui/toast";
import { accessApi, accessKey, useDurationSetting, usePresetSetting, type ShareView } from "./api";
import { clampLifetime, DEFAULT_LIFETIMES, durationWords, lifetimeError, presetOf, UNIT_SECONDS, type Unit } from "./logic";
import { closeShare, useShareRequest, type ShareRequest } from "./share-store";

/** The web ports a service answers on: its PORT (0), then each domain's own target port. */
export function webPorts(r: Pick<Resource, "httpPort" | "config"> | undefined): { value: number; label: string }[] {
  const out = [{ value: 0, label: r?.httpPort ? `PORT ${r.httpPort}` : "PORT" }];
  const domains = Array.isArray(r?.config?.domains) ? (r.config.domains as { kind?: string; targetPort?: number }[]) : [];
  for (const d of domains)
    if (d.kind !== "tcp" && d.kind !== "udp" && d.targetPort && d.targetPort !== r?.httpPort && !out.some((o) => o.value === d.targetPort))
      out.push({ value: d.targetPort, label: String(d.targetPort) });
  return out;
}

/** Mounted once (RootLayout): keeps the last request so the dialog can animate out. */
export function ShareHost() {
  const req = useShareRequest();
  const [last, setLast] = useState(req);
  if (req && req !== last) setLast(req);
  if (!last) return null;
  return <ShareDialog key={last.n} req={last} open={!!req} />;
}

function ShareDialog({ req, open }: { req: ShareRequest; open: boolean }) {
  const r = useResource(req.envId, req.resourceId);
  const max = useDurationSetting("share.max_lifetime", 7 * 86_400);
  const def = clampLifetime(useDurationSetting("share.default_lifetime", 3600), max);
  const lifetimes = usePresetSetting("ui.share.lifetime_presets", DEFAULT_LIFETIMES);
  const [preset, setPreset] = useState<string>(() => presetOf(def, lifetimes));
  const [amount, setAmount] = useState(() => String(def % 86_400 === 0 ? def / 86_400 : def % 3600 === 0 ? def / 3600 : Math.round(def / 60)));
  const [unit, setUnit] = useState<Unit>(() => (def % 86_400 === 0 ? "d" : def % 3600 === 0 ? "h" : "m"));
  const [password, setPassword] = useState("");
  const [uses, setUses] = useState("");
  const [note, setNote] = useState("");
  const ports = webPorts(r);
  const [port, setPort] = useState(req.port ?? 0);
  const [error, setError] = useState<string | null>(null);
  const [opened] = useState(() => Date.now());
  const [made, setMade] = useState<ShareView | null>(null);
  const qc = useQueryClient();
  const spring = useSpring("bouncy");
  const reduce = useReduce();

  const custom = preset === "custom";
  const seconds = custom ? Number(amount) * UNIT_SECONDS[unit] : (lifetimes.find((p) => p.label === preset)?.seconds ?? def);
  const lifeErr = custom ? lifetimeError(seconds, max) : null;
  const usesN = uses.trim() === "" ? 0 : Number(uses);
  const usesErr = !Number.isInteger(usesN) || usesN < 0 ? "A whole number of visitors, or empty for no limit." : null;
  const name = r?.name ?? "this service";

  const create = async () => {
    if (lifeErr || usesErr) return;
    setError(null);
    try {
      const link = await accessApi.share(req.resourceId, { lifetimeSeconds: seconds, port: port || undefined, password: password || undefined, maxUses: usesN || undefined, note: note.trim() || undefined });
      qc.setQueryData<ShareView[]>(accessKey.shares(req.envId), (l) => (l ? [link, ...l.filter((x) => x.id !== link.id)] : l));
      void qc.invalidateQueries({ queryKey: accessKey.shares(req.envId) });
      setMade(link);
      let copied = false;
      try {
        await navigator.clipboard.writeText(link.url);
        copied = true;
      } catch {
        // The click's permission may have lapsed while the request ran: the copy button below still works.
      }
      toast({ tone: "success", title: copied ? "Share link copied" : "Share link ready", description: `${link.host} works for ${durationWords(seconds)}.` });
    } catch (e) {
      setError(errorText(e));
    }
  };

  const footer = made ? (
    <>
      <Button size="sm" variant="ghost" onClick={() => setMade(null)}>
        Share another
      </Button>
      <Button size="sm" variant="primary" onClick={closeShare}>
        Done
      </Button>
    </>
  ) : (
    <>
      <Button size="sm" variant="ghost" onClick={closeShare}>
        Cancel
      </Button>
      <Button size="sm" variant="primary" icon={Share2} disabled={!!lifeErr || !!usesErr} onClick={create}>
        Create link
      </Button>
    </>
  );

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && closeShare()}
      size="sm"
      title={made ? "Link ready" : `Share ${name}`}
      description={made ? undefined : "Anyone with the link can open it until it expires, is used up or you revoke it. The service's own access policy does not apply on the link."}
      footer={footer}
    >
      <AnimatePresence mode="popLayout" initial={false}>
        {made ? (
          <motion.div
            key="made"
            initial={{ opacity: 0, scale: reduce ? 1 : 0.96, filter: "blur(2px)" }}
            animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
            exit={{ opacity: 0, filter: "blur(2px)", transition: { duration: 0.1 } }}
            transition={spring}
            className="flex flex-col gap-3"
          >
            <div className="flex items-center gap-2.5">
              <motion.span
                initial={{ scale: reduce ? 1 : 0.6, rotate: reduce ? 0 : -20 }}
                animate={{ scale: 1, rotate: 0 }}
                transition={spring}
                className="grid size-8 shrink-0 place-items-center rounded-full bg-live/15 text-live"
              >
                <Check size={16} strokeWidth={2.5} />
              </motion.span>
              <p className="text-xs text-fg-muted">
                Works for {durationWords(seconds)}, until {new Date(made.expiresAt).toLocaleString(undefined, { weekday: "short", hour: "2-digit", minute: "2-digit" })}
                {made.maxUses ? ` · ${made.maxUses} ${made.maxUses === 1 ? "visitor" : "visitors"}` : ""}
                {made.hasPassword ? " · password" : ""}
              </p>
            </div>
            <div className="flex h-9 items-center gap-1 rounded-sm bg-surface-2 pr-1 pl-2.5 shadow-[0_0_0_1px_var(--color-line)]">
              <Link2 size={13} className="shrink-0 text-fg-subtle" aria-hidden />
              <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg select-all">{made.url}</span>
              <CopyButton text={made.url} what="share link" />
              <a
                href={made.url}
                target="_blank"
                rel="noreferrer"
                aria-label="Open the link"
                className="k-ring grid size-6 place-items-center rounded-xs text-fg-subtle outline-none transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-90"
              >
                <ExternalLink size={13} />
              </a>
            </div>
            {!made.serving && (
              <p className="text-2xs text-warning">
                {name} has no running deployment on its router yet, so the link answers with an error until it does. Deploy it from the Deployments tab.
              </p>
            )}
          </motion.div>
        ) : (
          <motion.div key="form" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring} className="flex flex-col gap-3">
            <Field label="Works for" hint={custom ? undefined : `Until ${new Date(opened + seconds * 1000).toLocaleString(undefined, { weekday: "short", hour: "2-digit", minute: "2-digit" })}. At most ${durationWords(max)}.`} error={lifeErr}>
              <div className="flex flex-col gap-2">
                <Segmented
                  size="sm"
                  aria-label="Lifetime"
                  value={preset}
                  onChange={setPreset}
                  items={[
                    ...lifetimes.map((p) => ({ value: p.label, label: p.label, disabled: p.seconds > max ? `Longer than share.max_lifetime (${durationWords(max)})` : undefined })),
                    { value: "custom", label: "Custom" },
                  ]}
                />
                <AnimatePresence initial={false}>
                  {custom && (
                    <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                      <div className="flex gap-2 p-px">
                        <Input aria-label="Amount" type="number" min={1} mono value={amount} onChange={(e) => setAmount(e.target.value)} className="w-24" />
                        <Select<Unit>
                          aria-label="Unit"
                          value={unit}
                          onChange={setUnit}
                          items={[
                            { value: "m", label: "minutes" },
                            { value: "h", label: "hours" },
                            { value: "d", label: "days" },
                          ]}
                        />
                      </div>
                    </motion.div>
                  )}
                </AnimatePresence>
              </div>
            </Field>
            {ports.length > 1 && (
              <Field label="Port" hint="The web port inside the service the link opens.">
                <Segmented size="sm" aria-label="Port" value={String(port)} onChange={(v) => setPort(Number(v))} items={ports.map((p) => ({ value: String(p.value), label: p.label }))} />
              </Field>
            )}
            <div className="grid grid-cols-2 gap-3">
              <Field label="Password" hint="Optional. Visitors type it once." htmlFor="share-password">
                <Input id="share-password" type="password" autoComplete="new-password" maxLength={200} placeholder="None" value={password} onChange={(e) => setPassword(e.target.value)} />
              </Field>
              <Field label="Visitors" hint="Optional. One per browser." error={usesErr} htmlFor="share-uses">
                <Input id="share-uses" type="number" min={1} mono placeholder="No limit" value={uses} onChange={(e) => setUses(e.target.value)} />
              </Field>
            </div>
            <Field label="Note" hint="Optional. Who or what it is for." htmlFor="share-note">
              <Input id="share-note" maxLength={200} placeholder="Design review" value={note} onChange={(e) => setNote(e.target.value)} />
            </Field>
            <ErrorNote text={error} />
          </motion.div>
        )}
      </AnimatePresence>
    </Dialog>
  );
}
