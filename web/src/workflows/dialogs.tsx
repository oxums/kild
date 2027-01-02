// The dialogs of workflows: start one, send an event, a new token. Whoever
// draws a list or a run has them through useFlowUi.
import { useQuery } from "@tanstack/react-query";
import { KeyRound, Play, Send } from "lucide-react";
import { useId, useRef, useState, type KeyboardEvent, type ReactNode, type Ref } from "react";
import type { Environment } from "@/api/types";
import { Checkbox } from "@/envs/parts";
import { parseJsonField } from "@/forms/json";
import { SecretInput } from "@/settings/ai/dialogs";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { cn } from "@/lib/cn";
import { Field, Input, Textarea } from "@/ui/input";
import { Select } from "@/ui/select";
import { toast } from "@/ui/toast";
import { errText } from "@/traces/http";
import { useOpenKey } from "@/traces/parts";
import { workflowsApi } from "./api";
import { ownSecret, runs, shortId } from "./logic";
import { idOf, type FlowUi } from "./menus";
import * as ops from "./ops";
import { readAgain, useOverview, wk } from "./queries";
import type { Workflow, WorkflowApp } from "./types";

type App = Pick<WorkflowApp, "serviceId" | "serviceName">;

/** ⌘/Ctrl+Enter sends from anywhere in a form. */
const sendOn = (go: () => unknown) => (e: KeyboardEvent) => {
  if (e.key !== "Enter" || !(e.metaKey || e.ctrlKey)) return;
  e.preventDefault();
  void go();
};

/** start: the address asks for the dialog; started takes that back. */
export function useFlowUi(projectId: string, envs: readonly Environment[], o: { keys?: boolean; open(run: string): void; show: FlowUi["show"]; start?: boolean; started?(): void }): { ui: FlowUi; dialogs: ReactNode } {
  const { canAct, canManage } = useOverview(projectId).data ?? {};
  const [starting, setStarting] = useState<{ w?: Workflow } | null>(null);
  const [sending, setSending] = useState<{ env?: string; name?: string } | null>(null);
  const [rotating, setRotating] = useState<App | null>(null);
  const [testing, setTesting] = useState<Workflow | null>(null);
  const [secret, setSecret] = useState<Workflow | null>(null);
  const envName = (id: string) => envs.find((e) => e.id === id)?.name ?? "this environment";
  const ui: FlowUi = {
    projectId,
    keys: !!o.keys,
    envName,
    // Until it is known, nothing says no: the server decides anyway.
    no: (envId) => (!canAct || canAct.includes(envId) ? false : `You may see the workflows of ${envName(envId)}, but not change them. That needs the deployer role. An owner of the project gives it.`),
    noToken: (envId) => (!canManage || canManage.includes(envId) ? false : "A new token needs the admin role. An owner of the project gives it."),
    open: o.open,
    show: o.show,
    askStart: (w) => setStarting({ w }),
    askEvent: (env, name) => setSending({ env, name }),
    askRotate: setRotating,
    askTest: setTesting,
    askSecret: setSecret,
  };
  const start = starting ?? (o.start ? {} : null);
  return {
    ui,
    dialogs: (
      <>
        <StartDialog
          key={`s${useOpenKey(!!start)}`}
          ui={ui}
          open={!!start}
          first={start?.w}
          onClose={() => {
            setStarting(null);
            if (o.start) o.started?.();
          }}
        />
        <StartDialog key={`t${useOpenKey(!!testing)}`} ui={ui} open={!!testing} first={testing ?? undefined} test onClose={() => setTesting(null)} />
        <SecretDialog key={`h${useOpenKey(!!secret)}`} ui={ui} flow={secret} onClose={() => setSecret(null)} />
        <EventDialog key={`e${useOpenKey(!!sending)}`} ui={ui} envs={envs} open={!!sending} first={sending ?? {}} onClose={() => setSending(null)} />
        <RotateDialog key={`r${useOpenKey(!!rotating)}`} ui={ui} app={rotating} onClose={() => setRotating(null)} />
      </>
    ),
  };
}

/**
 * The JSON a run or an event gets, with what is wrong with it below, whose line is always there.
 * fixed: it does not grow with what is loaded into it, which would push the buttons away.
 */
function Json({ id, label, value, onChange, hint, ref, fixed }: { fixed?: boolean; ref?: Ref<HTMLTextAreaElement>; id: string; label: string; value: string; onChange(v: string): void; hint?: string }) {
  const r = parseJsonField(value);
  return (
    <Field label={label} htmlFor={id} error={"error" in r ? r.error : undefined} hint={hint}>
      <Textarea ref={ref} id={id} mono rows={fixed ? 10 : 6} spellCheck={false} value={value} placeholder="null" onChange={(e) => onChange(e.target.value)} className={cn("max-h-72", fixed && "field-sizing-fixed")} />
    </Field>
  );
}
const valueOf = (text: string) => {
  const r = parseJsonField(text);
  return "value" in r ? { data: r.value ?? null } : null;
};

/** test: as a call of its webhook. */
function StartDialog({ ui, open, first: asked, test, onClose }: { ui: FlowUi; open: boolean; first?: Workflow; test?: boolean; onClose(): void }) {
  // What was asked stays while the dialog closes.
  const [first, setFirst] = useState(asked);
  if (asked && asked !== first) setFirst(asked);
  const all = useOverview(ui.projectId).data?.workflows;
  const list = (all ?? []).filter((w) => !w.old);
  const mine = list.filter((w) => !ui.no(w.environmentId));
  const [picked, setPicked] = useState(first && idOf(first));
  const w = mine.find((x) => idOf(x) === picked) ?? (picked ? undefined : mine[0]);
  const [typed, setTyped] = useState<string>();
  const [key, setKey] = useState("");
  const [id, kid] = [useId(), useId()];
  const input = useRef<HTMLTextAreaElement>(null);
  // What the newest run got is the best example there is. One that starts meanwhile changes nothing that somebody reads here.
  const [like, setLike] = useState<{ w?: string; run?: string }>({});
  if (w && like.w !== idOf(w)) setLike({ w: idOf(w), run: w.last[0]?.id });
  const last = w && like.w === idOf(w) ? like.run : undefined;
  const q = useQuery({ queryKey: [...wk.one(ui.projectId, last ?? ""), "input"], queryFn: () => ops.lastInput(ui.projectId, last!), enabled: open && !!last, staleTime: Infinity, retry: false });
  const before = q.data;
  const loading = typed === undefined && q.isLoading;
  const text = typed ?? before?.text ?? "";
  // Text that still has the mask in it would start the run with the mask.
  const masked = !!before?.mask && text.includes(before.mask);
  const body = valueOf(text);
  const ready = !!w && !!body && !loading && !masked;
  const go = async () => {
    if (!w || !body || !ready) return;
    try {
      if (test) {
        const c = await workflowsApi.testHook(w.serviceId, w.name, body.data);
        if (!c.run) return void toast({ title: "The call was refused", description: c.reason, tone: "danger" });
        toast({ title: `${w.name} starts`, tone: "success" });
        onClose();
        return ui.open(c.run);
      }
      const r = await workflowsApi.start(w.environmentId, { workflow: w.name, service: w.serviceId, ...body, ...(key.trim() && { key: key.trim() }) });
      toast(r.created ? { title: `${w.name} starts`, tone: "success" } : { title: "This key was used before", description: "This is the run it started then. Use another key, or none, to start a new one.", tone: "info" });
      onClose();
      ui.open(r.id);
    } catch (e) {
      toast({ title: `Couldn't start ${w.name}`, description: errText(e), tone: "danger" });
    } finally {
      void readAgain(ui.projectId);
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={test ? `Send a test to ${first?.name}` : first ? `Run ${first.name}` : "Run a workflow"}
      description={test ? "A call as its sender makes it. It starts a real run." : undefined}
      initialFocus={input}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" icon={test ? Send : Play} disabled={!ready} onClick={go}>
            {test ? "Send" : "Run"}
          </Button>
        </>
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- ⌘Enter runs it; the button does the same */}
      <div className="flex flex-col gap-3" onKeyDown={sendOn(go)}>
        {!test && <Field label="Workflow" hint={all && !mine.length ? (list.length ? "You may not start workflows here. That needs the deployer role." : "No running service has one yet.") : undefined}>
          <Select
            aria-label="Workflow"
            value={w ? idOf(w) : null}
            placeholder="None"
            onChange={(v) => {
              setPicked(v);
              setTyped(undefined);
            }}
            items={mine.map((x) => ({ value: idOf(x), label: x.name, hint: `${x.serviceName}, ${ui.envName(x.environmentId)}` }))}
          />
        </Field>}
        <Json fixed ref={input} id={id} label={test ? "Body" : "Input"} value={text} onChange={setTyped} hint={loading ? "Loading the last input…" : masked ? `${before!.mask} stands for a secret that is not shown. Type its value to run this.` : before && typed === undefined && last ? `As in the last run ${shortId(last)}` : undefined} />
        {!test && <Field label="Key" htmlFor={kid} hint="Starting again with the same key starts nothing new">
          <Input id={kid} mono placeholder="None" maxLength={200} value={key} onChange={(e) => setKey(e.target.value)} />
        </Field>}
      </div>
    </Dialog>
  );
}

function EventDialog({ ui, envs, open, first, onClose }: { ui: FlowUi; envs: readonly Environment[]; open: boolean; first: { env?: string; name?: string }; onClose(): void }) {
  const v = useOverview(ui.projectId).data;
  const where = envs.filter((e) => !ui.no(e.id) && (e.id === first.env || v?.apps.some((a) => a.environmentId === e.id)));
  const [env, setEnv] = useState(first.env);
  const envId = env ?? where[0]?.id;
  const names = [...new Set((v?.workflows ?? []).filter((w) => w.environmentId === envId).flatMap((w) => w.events))];
  const [name, setName] = useState(first.name ?? "");
  const [text, setText] = useState("");
  const [match, setMatch] = useState("");
  const [id, nid, mid, lid] = [useId(), useId(), useId(), useId()];
  const body = valueOf(text);
  const ok = !!envId && !!name.trim() && !!body;
  const go = async () => {
    if (!ok) return;
    try {
      const r = await workflowsApi.send(envId, { name: name.trim(), ...body, ...(match.trim() && { match: match.trim() }) });
      const did = [r.started.length && `${runs(r.started.length)} started`, r.woken && `${runs(r.woken)} went on`].filter(Boolean).join(", ");
      const one = r.started.length === 1 ? r.started[0]! : undefined;
      toast({ title: `${name.trim()} was sent`, description: did || "Nothing starts with it or waits for it.", tone: did ? "success" : "info", ...(one && { action: { label: "Open run", onClick: () => ui.open(one) } }) });
      onClose();
    } catch (e) {
      toast({ title: `Couldn't send ${name.trim()}`, description: errText(e), tone: "danger" });
    } finally {
      void readAgain(ui.projectId);
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Send an event"
      description="Workflows start with it, or wait for it."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" icon={Send} disabled={!ok} onClick={go}>
            Send
          </Button>
        </>
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- ⌘Enter sends; the button does the same */}
      <div className="flex flex-col gap-3" onKeyDown={sendOn(go)}>
        <div className="grid grid-cols-2 gap-3">
          <Field label="Name" htmlFor={nid}>
            <Input id={nid} mono list={lid} placeholder={names[0] ?? "user.created"} value={name} onChange={(e) => setName(e.target.value)} />
            <datalist id={lid}>
              {names.map((n) => (
                <option key={n} value={n}>
                  {n}
                </option>
              ))}
            </datalist>
          </Field>
          <Field label="Environment">
            <Select aria-label="Environment" value={envId ?? null} placeholder="None" onChange={setEnv} items={where.map((e) => ({ value: e.id, label: e.name }))} />
          </Field>
        </div>
        <Json id={id} label="Data" value={text} onChange={setText} />
        <Field label="Match" htmlFor={mid} hint="Only runs that wait with the same match go on, and those with none">
          <Input id={mid} mono placeholder="None" value={match} onChange={(e) => setMatch(e.target.value)} />
        </Field>
      </div>
    </Dialog>
  );
}

/** The secret of a webhook: the one that the sender made, or a new one of Kild. */
function SecretDialog({ ui, flow, onClose }: { ui: FlowUi; flow: Workflow | null; onClose(): void }) {
  // What was asked stays while the dialog closes.
  const [w, setW] = useState(flow);
  if (flow && flow !== w) setW(flow);
  const [text, setText] = useState("");
  const [now, setNow] = useState(false);
  const id = useId();
  const check = w?.webhook?.check ?? "secret";
  const own = ownSecret(check);
  const fresh = !text.trim();
  const ok = !!w && (own || !fresh);
  const go = async () => {
    if (!ok) return;
    try {
      const r = await workflowsApi.setHookSecret(w.serviceId, w.name, { ...(!fresh && { secret: text.trim() }), ...(now && { now }) });
      const until = r.prevUntil && `The one before works until ${new Date(r.prevUntil).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}.`;
      onClose();
      ui.show({ hook: idOf(w) });
      toast({ title: fresh ? `${w.name} has a new secret` : `${w.name} checks calls with it`, description: [fresh && "Put it in at the sender.", until].filter(Boolean).join(" ") || undefined, tone: "success", ...(fresh && { action: { label: "Copy secret", onClick: () => void ops.copy(r.secret, "the secret") } }) });
    } catch (e) {
      toast({ title: "Couldn't change the secret", description: errText(e), tone: "danger" });
    } finally {
      void readAgain(ui.projectId);
    }
  };
  return (
    <Dialog
      open={!!flow}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      title={w?.webhook?.noSecret ? `Secret for ${w.name}` : `New secret for ${w?.name}?`}
      description={own ? "Put it in at the sender too, or its calls are refused." : "Stripe shows it on the page of the webhook, as its signing secret."}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" icon={KeyRound} disabled={!ok} onClick={go}>
            {fresh && own ? "Make one" : "Save"}
          </Button>
        </>
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Enter saves it; the button does the same */}
      <div className="flex flex-col gap-3" onKeyDown={(e) => e.key === "Enter" && e.target instanceof HTMLInputElement && e.target.type !== "checkbox" && ok && (e.preventDefault(), void go())}>
        <Field label="The sender's secret" htmlFor={id} hint={own ? "Empty: Kild makes one" : undefined}>
          <SecretInput id={id} autoFocus value={text} onChange={setText} placeholder={check === "stripe" || check === "standard" ? "whsec_…" : "None"} />
        </Field>
        {!w?.webhook?.noSecret && (
          // oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside
          <label className="flex w-max cursor-pointer items-center gap-2 text-xs text-fg">
            <Checkbox checked={now} onChange={setNow} label="Stop the old one now" />
            Stop the old one now
          </label>
        )}
      </div>
    </Dialog>
  );
}

function RotateDialog({ ui, app, onClose }: { ui: FlowUi; app: App | null; onClose(): void }) {
  // What was asked stays while the dialog closes.
  const [last, setLast] = useState(app);
  if (app && app !== last) setLast(app);
  const name = last?.serviceName ?? "";
  const [typed, setTyped] = useState("");
  const [redeploy, setRedeploy] = useState(true);
  const id = useId();
  const ok = !!last && typed.trim() === name;
  const go = async () => {
    if (!ok) return;
    try {
      await workflowsApi.rotate(last.serviceId, name, redeploy);
      toast({ title: `${name} has a new token`, description: redeploy ? "It is deployed again with it." : "Deploy it, or it cannot start workflows or send events.", tone: "success" });
      onClose();
    } catch (e) {
      toast({ title: "Couldn't change the token", description: errText(e), tone: "danger" });
    } finally {
      void readAgain(ui.projectId);
    }
  };
  return (
    <Dialog
      open={!!app}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      title={`New workflow token for ${name}?`}
      description="KILD_WORKFLOW_TOKEN stops working at once: until the next deployment the app cannot start workflows or send events. Runs go on."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="danger" icon={KeyRound} disabled={!ok} onClick={go}>
            New token
          </Button>
        </>
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Enter does it once the name matches; the button does the same */}
      <div className="flex flex-col gap-3" onKeyDown={(e) => e.key === "Enter" && ok && (e.preventDefault(), void go())}>
        {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside */}
        <label className="flex w-max cursor-pointer items-center gap-2 text-xs text-fg">
          <Checkbox checked={redeploy} onChange={setRedeploy} label="Deploy it again right away" />
          Deploy it again right away
        </label>
        <Field label={<>Type <span className="font-mono text-fg">{name}</span> to confirm</>} htmlFor={id}>
          <Input id={id} mono autoComplete="off" spellCheck={false} placeholder={name} value={typed} onChange={(e) => setTyped(e.target.value)} />
        </Field>
      </div>
    </Dialog>
  );
}
