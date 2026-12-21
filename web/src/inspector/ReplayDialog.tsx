// Replay a recorded request: where it goes and what happens to its
// signature. Strip is the default (signature and credential headers left
// out, the OWASP webhook cheat sheet's advice); Keep needs Edit and warns
// when the provider will refuse the old timestamp; Sign again takes the
// endpoint's secret for this replay only (Stripe, GitHub, Slack, Standard
// Webhooks). Another environment gets the service of the same name; an
// address goes through the outbound guard. Sending to a laptop is the CLI's
// job: kild inspector replay <id> --to http://localhost:3000.
import { Copy, Laptop } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { useEnvironmentView, useProjects } from "@/api/queries";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { signatureWindows } from "./logic";
import { openReplay, replay, useReplayRequest } from "./ops";
import { useCapture } from "./queries";
import type { ReplayInput, ReplayTargetKind, ResignScheme, SignatureMode } from "./types";

const schemes: { value: ResignScheme; label: string; description: string }[] = [
  { value: "stripe", label: "Stripe", description: "Stripe-Signature: t=…,v1=HMAC(t.body)" },
  { value: "github", label: "GitHub", description: "X-Hub-Signature-256: HMAC(body)" },
  { value: "slack", label: "Slack", description: "X-Slack-Signature: v0=HMAC(v0:t:body)" },
  { value: "standard", label: "Standard Webhooks", description: "webhook-signature: v1,HMAC(id.t.body) (Svix and others)" },
];
const providerScheme: Record<string, ResignScheme> = { stripe: "stripe", github: "github", slack: "slack", standard: "standard" };

export function ReplayDialog() {
  const req = useReplayRequest();
  // Keep the last request while the dialog animates out.
  const [shown, setShown] = useState(req);
  if (req && req !== shown) setShown(req);
  const r = req ?? shown;
  return (
    <Dialog
      open={!!req}
      onOpenChange={(o) => !o && openReplay(null)}
      title={r ? (r.pick === "same" ? "Replay" : "Replay to…") : "Replay"}
      description={r ? `${r.capture.method} ${r.capture.path}` : undefined}
      size="md"
    >
      {r && <Form key={r.capture.id + r.pick} req={r} />}
    </Dialog>
  );
}

function Form({ req }: { req: NonNullable<ReturnType<typeof useReplayRequest>> }) {
  const { envId, capture: s, canEdit } = req;
  const d = useCapture(envId, s.id, false).data;
  const services = (useEnvironmentView(envId).data?.resources ?? []).filter((x) => x.kind === "service");
  const projects = useProjects().data;
  const here = projects?.environments.find((e) => e.id === envId);
  const others = (projects?.environments ?? []).filter((e) => e.projectId === here?.projectId && e.id !== envId);
  const own = !!s.service;
  // Picks override defaults derived from data that may still be loading.
  const [targetPick, setTarget] = useState<ReplayTargetKind | null>(null);
  const [servicePick, setService] = useState<string | null>(null);
  const [envPick, setEnvironment] = useState<string | null>(null);
  const [schemePick, setScheme] = useState<ResignScheme | null>(null);
  const [url, setUrl] = useState("");
  const [mode, setMode] = useState<SignatureMode>("strip");
  const [secret, setSecret] = useState("");
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const target = targetPick ?? (req.pick === "same" && own ? "service" : own && others.length ? "environment" : "url");
  const service = servicePick ?? s.service ?? services[0]?.id ?? "";
  const environment = envPick ?? others[0]?.id ?? "";
  const scheme = schemePick ?? providerScheme[d?.signature?.provider ?? ""] ?? "stripe";

  const sig = d?.signature;
  const stale = mode === "keep" && sig?.timestamped && !!sig.toleranceSeconds && (sig.ageSeconds ?? 0) > sig.toleranceSeconds;
  const label =
    target === "service" ? (services.find((x) => x.id === service)?.name ?? "the service") : target === "environment" ? (others.find((e) => e.id === environment)?.name ?? "the environment") : url || "the address";
  const problem = ((): string | null => {
    if (d && !d.replayable) return d.notReplayable ?? "This recording cannot be replayed.";
    if (target === "service" && !service) return "Pick a service.";
    if (target === "environment" && !environment) return "This project has no other environment.";
    if (target === "url" && !/^https?:\/\/\S+$/.test(url.trim())) return "Type an address starting with https:// (or http://).";
    if (mode === "resign" && !secret) return "Paste the endpoint's signing secret.";
    return null;
  })();

  const send = async () => {
    const input: ReplayInput = { target, signatures: mode };
    if (target === "service") input.service = service;
    if (target === "environment") input.environment = environment;
    if (target === "url") input.url = url.trim();
    if (mode === "resign") Object.assign(input, { scheme, secret });
    if (await replay(envId, s, input, label)) openReplay(null);
  };
  const cli = `kild inspector replay ${s.id} --to http://localhost:3000`;

  return (
    <div className="flex flex-col gap-4 px-5 pb-5">
      <Field label="Send to">
        <Segmented<ReplayTargetKind>
          aria-label="Send to"
          value={target}
          onChange={setTarget}
          items={[
            { value: "service", label: "A service here" },
            { value: "environment", label: "Another environment", disabled: !own ? "This came on a capture URL: pick a service or an address" : others.length ? undefined : "This project has one environment" },
            { value: "url", label: "An address" },
          ]}
        />
      </Field>
      {/* One row high whichever target: switching never moves the rest. */}
      <div className="min-h-[60px]">
        {target === "service" && (
          <Field label="Service">
            <Select aria-label="Service" value={service} onChange={setService} items={services.map((x) => ({ value: x.id, label: x.name, description: x.id === s.service ? "Where it was recorded" : undefined }))} />
          </Field>
        )}
        {target === "environment" && (
          <Field label="Environment" hint="The service with the same name there gets it. Needs Deploy there.">
            <Select aria-label="Environment" value={environment} onChange={setEnvironment} items={others.map((e) => ({ value: e.id, label: e.name, badge: e.protected ? "protected" : undefined }))} />
          </Field>
        )}
        {target === "url" && (
          <Field label="Address" hint="The recording's path and query are added. Private addresses are refused unless outbound.allowed_hosts lists them.">
            <Input mono placeholder="https://staging.example.com" value={url} onChange={(e) => setUrl(e.target.value)} autoFocus />
          </Field>
        )}
      </div>
      <Field label="Signature and credentials">
        <Segmented<SignatureMode>
          aria-label="Signature and credentials"
          value={mode}
          onChange={setMode}
          items={[
            { value: "strip", label: "Leave out", title: "Authorization, cookies and signature headers are not sent (inspector.redact.headers)" },
            { value: "keep", label: "Send as recorded", disabled: canEdit ? undefined : "Needs Edit on this environment (the original secrets are sent)" },
            { value: "resign", label: "Sign again", title: "Sign with the endpoint's secret and a fresh timestamp" },
          ]}
        />
      </Field>
      <AnimatePresence initial={false} mode="popLayout">
        {mode === "resign" && (
          <motion.div key="resign" className="flex flex-col gap-3" initial={{ opacity: 0, y: reduce ? 0 : -4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring}>
            <Field label="Scheme">
              <Select aria-label="Scheme" value={scheme} onChange={setScheme} items={schemes} />
            </Field>
            <Field label="Signing secret" hint="Used for this replay only: never stored or logged.">
              <Input mono type="password" autoComplete="off" placeholder={scheme === "stripe" ? "whsec_…" : "secret"} value={secret} onChange={(e) => setSecret(e.target.value)} />
            </Field>
          </motion.div>
        )}
        {mode === "keep" && sig && (
          <motion.div
            key="keep"
            className={stale ? "rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty" : "rounded-md bg-accent/[0.07] px-3 py-2 text-xs text-pretty"}
            initial={{ opacity: 0, y: reduce ? 0 : -4 }}
            animate={{ opacity: 1, y: 0 }}
            exit={{ opacity: 0, transition: { duration: 0.1 } }}
            transition={spring}
          >
            <p className="mb-1.5">{stale ? `${sig.provider} will refuse this: the signature is ${Math.round((sig.ageSeconds ?? 0) / 60)} minutes old. Sign again instead.` : sig.note}</p>
            <table className="w-full text-left text-2xs">
              <tbody>
                {signatureWindows.map((w) => (
                  <tr key={w.provider}>
                    <td className="py-0.5 pr-3 font-medium whitespace-nowrap">{w.provider}</td>
                    <td className="py-0.5 tabular">{w.window}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </motion.div>
        )}
      </AnimatePresence>
      <div className="flex items-center gap-2 rounded-md bg-surface-2 px-3 py-2 text-xs text-fg-muted">
        <Laptop size={14} className="shrink-0" />
        <span className="min-w-0 flex-1">
          To your laptop: <code className="font-mono text-fg">{cli}</code>
        </span>
        <Button size="xs" variant="ghost" icon={Copy} onClick={() => copy(cli, "command")}>
          Copy
        </Button>
      </div>
      <div className="flex items-center gap-2">
        <span className="min-h-4 min-w-0 flex-1 text-xs text-pretty text-fg-subtle">{problem ?? `To ${label}; recorded as a replay of ${s.id}.`}</span>
        <Button variant="ghost" onClick={() => openReplay(null)}>
          Cancel
        </Button>
        <Button variant="primary" disabled={!!problem} onClick={send}>
          Replay
        </Button>
      </div>
    </div>
  );
}
