// Rotation settings of one sealed variable (D205): how a new value is made
// (Random, Database, Hook, each explained in a line), how often (presets from
// ui.rotation.interval_presets, a custom count, or Off: by hand), and what
// the rotator needs. Saving stages it like any other edit; a new hook signing
// secret is shown once with Copy, like a new access token.
// References: AWS Secrets Manager's "Edit rotation" (automatic rotation on or
// off, a schedule in days), Doppler's rotation interval in days, 1Password's
// and Vercel's environment variable editors (one-line help per choice).
import { useQueryClient } from "@tanstack/react-query";
import { CalendarClock, KeyRound, Trash2, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useImperativeHandle, useRef, useState, type ReactNode, type RefObject } from "react";
import { useChangeset, useEnvironmentView, useResource } from "@/api/queries";
import { whole } from "@/data/ha/parts";
import { Checkbox, ErrorNote } from "@/envs/parts";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { discard, errorText, refreshEnv } from "@/panel/ops";
import { useResolvedSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { rotationApi, useIntervalPresets, useSecret, type RotationInput, type Rotator, type SecretView } from "./api";
import { defaultRotator, defaultUserVar, intervalLabel, ROTATOR_HELP } from "./logic";
import { closeRotation, type RotationRequest } from "./store";

const MAX_DAYS = 3650;

/** Slides a block in and out with a spring, so changing the rotator never jumps the form. */
function Reveal({ show, children }: { show: boolean; children: ReactNode }) {
  const spring = useSpring("bouncy");
  return (
    <AnimatePresence initial={false}>
      {show && (
        <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
          <div className="flex flex-col gap-3 p-px pt-3">{children}</div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

export function ScheduleDialog({ req, open }: { req: RotationRequest; open: boolean }) {
  const { secret, loaded, error } = useSecret(req.envId, req.owner, req.name);
  const [made, setMade] = useState<string | null>(null);
  const form = useRef<FormActions>(null);
  const ready = loaded && !error;
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && closeRotation()}
      size="sm"
      title={made ? "Signing secret" : `Rotation of ${req.name}`}
      description={made ? "Shown once. Your hook checks each request's signature with it (Standard Webhooks)." : `${req.ownerName === "shared" ? "A shared variable" : req.ownerName}. Saving stages the settings; apply them from the stage bar.`}
      footer={
        made ? (
          <Button size="sm" variant="primary" onClick={closeRotation}>
            Done
          </Button>
        ) : (
          <>
            {secret?.rotation?.rotator && (
              <Button size="sm" variant="ghost" icon={Trash2} onClick={() => form.current?.remove()}>
                Remove
              </Button>
            )}
            <span className="flex-1" />
            <Button size="sm" variant="ghost" onClick={closeRotation}>
              Cancel
            </Button>
            <Button size="sm" variant="primary" icon={CalendarClock} disabled={!ready} onClick={() => form.current?.save()}>
              Stage
            </Button>
          </>
        )
      }
    >
      {made ? (
        <SecretOnce value={made} />
      ) : error ? (
        <ErrorNote text={errorText(error)} />
      ) : !loaded ? (
        <div className="flex flex-col gap-3">
          <Skeleton className="h-7 rounded-sm" />
          <Skeleton className="h-7 rounded-sm" />
          <Skeleton className="h-16 rounded-sm" />
        </div>
      ) : (
        <Form req={req} secret={secret} onSecret={setMade} actions={form} />
      )}
    </Dialog>
  );
}

function SecretOnce({ value }: { value: string }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <motion.div initial={{ opacity: 0, scale: reduce ? 1 : 0.96, filter: "blur(2px)" }} animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }} transition={spring} className="flex flex-col gap-2">
      <div className="flex h-9 items-center gap-1 rounded-sm bg-surface-2 pr-1 pl-2.5 shadow-[0_0_0_1px_var(--color-line)]">
        <KeyRound size={13} className="shrink-0 text-fg-subtle" aria-hidden />
        <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg select-all">{value}</span>
        <CopyButton text={value} what="signing secret" />
      </div>
      <p className="text-2xs text-fg-subtle">Kild keeps it sealed and never shows it again. Lost it? Open these settings and save with “Make a new signing secret”.</p>
    </motion.div>
  );
}

interface FormActions {
  save(): Promise<void>;
  remove(): Promise<void>;
}

function Form({ req, secret, onSecret, actions }: { req: RotationRequest; secret: SecretView | null | undefined; onSecret(s: string): void; actions: RefObject<FormActions | null> }) {
  const cur = secret?.rotation;
  const owner = useResource(req.envId, req.owner === "shared" ? undefined : req.owner);
  const env = useEnvironmentView(req.envId).data;
  const presets = useIntervalPresets();
  const lengthDefault = useResolvedSetting("rotation.password.length")?.value;
  const changeset = useChangeset(req.envId);
  const staged = changeset?.changes.find((c) => c.resourceId === req.owner && c.path === `variables.${req.name}`);
  const qc = useQueryClient();

  const [rotator, setRotator] = useState<Rotator>(cur?.rotator ?? defaultRotator(req.name, owner?.kind));
  const [every, setEvery] = useState<string>(() => {
    const d = cur?.everyDays ?? 0;
    return !d ? "off" : presets.includes(d) ? String(d) : "custom";
  });
  const [custom, setCustom] = useState(String(cur?.everyDays || 30));
  const [length, setLength] = useState(cur?.length ? String(cur.length) : "");
  const [database, setDatabase] = useState(cur?.database ?? (owner?.kind === "database" ? req.owner : ""));
  const [userVar, setUserVar] = useState(cur?.userVar ?? "");
  const [hookKind, setHookKind] = useState<"url" | "fn">(cur?.hook?.startsWith("fn:") ? "fn" : "url");
  const [url, setUrl] = useState(cur?.hook && !cur.hook.startsWith("fn:") ? cur.hook : "");
  const [fn, setFn] = useState(cur?.hook?.startsWith("fn:") ? cur.hook.slice(3) : "");
  const [regen, setRegen] = useState(false);
  const [tried, setTried] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const spring = useSpring("bouncy");

  const databases = whole(env?.resources ?? []).filter((r) => r.kind === "database");
  const functions = (env?.resources ?? []).filter((r) => r.kind === "function");
  const days = every === "off" ? 0 : every === "custom" ? Number(custom) : Number(every);
  const daysErr = every === "custom" && !(Number.isInteger(days) && days >= 1 && days <= MAX_DAYS) ? `A whole number of days, 1 to ${MAX_DAYS}.` : null;
  const lengthN = length.trim() === "" ? 0 : Number(length);
  const lengthErr = !Number.isInteger(lengthN) || lengthN < 0 || (lengthN > 0 && (lengthN < 16 || lengthN > 256)) ? "16 to 256 characters, or empty for the default." : null;
  const dbErr = rotator === "database" && !database ? "Pick the database whose login this is." : null;
  const hook = hookKind === "fn" ? (fn ? `fn:${fn}` : "") : url.trim();
  const hookErr = rotator !== "hook" ? null : hookKind === "fn" ? (fn ? null : "Pick the function that makes the new value.") : /^https:\/\/[^\s/]+/i.test(hook) ? null : "An https:// address your hook answers on.";
  const problem = daysErr ?? (rotator !== "hook" ? lengthErr : null) ?? dbErr ?? hookErr;

  const save = async () => {
    setTried(true);
    if (problem) return;
    setError(null);
    const body: RotationInput = {
      rotator,
      everyDays: days || undefined,
      ...(rotator !== "hook" && lengthN ? { length: lengthN } : {}),
      ...(rotator === "database" ? { database, userVar: userVar.trim() || undefined } : {}),
      ...(rotator === "hook" ? { hook, regenerateSecret: regen || undefined } : {}),
    };
    try {
      const out = await rotationApi.configure(req, body);
      void refreshEnv(req.envId);
      void qc.invalidateQueries({ queryKey: ["rotation", req.envId] });
      toast({ tone: "success", title: "Rotation settings staged", description: days ? `${req.name} rotates every ${days} days once applied.` : `${req.name} rotates by hand only once applied.` });
      if (out.hookSecret) onSecret(out.hookSecret);
      else closeRotation();
    } catch (e) {
      setError(errorText(e));
    }
  };

  const remove = async () => {
    const ok = await confirm({
      title: `Stop rotating ${req.name}?`,
      body: "Its schedule and rotator settings are removed (staged, so Review can undo it). The value itself stays as it is; its age warning comes back past secrets.age.warn.",
      confirmLabel: "Remove settings",
      danger: true,
    });
    if (!ok) return;
    try {
      await rotationApi.unconfigure(req);
      void refreshEnv(req.envId);
      toast({ tone: "success", title: "Rotation settings removal staged" });
      closeRotation();
    } catch (e) {
      setError(errorText(e));
    }
  };

  // The dialog's footer runs these: its buttons track the request (the fill spinner after ui.feedback.spinner_delay).
  useImperativeHandle(actions, () => ({ save, remove }));

  return (
    <form
      className="flex flex-col gap-3"
      onSubmit={(e) => {
        e.preventDefault();
        void save();
      }}
    >
      <AnimatePresence initial={false}>
        {staged && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex items-center gap-2 rounded-md bg-staged/[0.08] py-1 pr-1 pl-2.5 text-2xs text-staged">
              <span className="flex-1">A change to {req.name} is staged: it takes effect when the stage bar applies it.</span>
              <IconButton label="Undo staged change" icon={Undo2} size="icon-sm" onClick={() => discard(req.envId, staged)} />
            </div>
          </motion.div>
        )}
      </AnimatePresence>
      <Field label="New value from">
        <div className="flex flex-col gap-1.5">
          <Segmented<Rotator>
            size="sm"
            aria-label="Rotator"
            value={rotator}
            onChange={setRotator}
            items={[
              { value: "random", label: "Random" },
              { value: "database", label: "Database", disabled: databases.length ? undefined : "This environment has no database" },
              { value: "hook", label: "Hook" },
            ]}
          />
          <AnimatePresence mode="popLayout" initial={false}>
            <motion.p key={rotator} initial={{ opacity: 0, y: 3 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.08 } }} transition={spring} className="min-h-8 text-2xs leading-4 text-fg-subtle">
              {ROTATOR_HELP[rotator]}
            </motion.p>
          </AnimatePresence>
        </div>
      </Field>

      <Field label="Every" hint={days ? `Rotates once the value is ${days} days old${secret?.ageDays ? ` (it is ${secret.ageDays} now)` : ""}.` : "Only when you press Rotate now. The age warning still applies."} error={tried ? daysErr : null}>
        <div className="flex flex-col gap-2">
          <Segmented
            size="sm"
            aria-label="Interval"
            value={every}
            onChange={setEvery}
            items={[{ value: "off", label: "Off" }, ...presets.map((d) => ({ value: String(d), label: intervalLabel(d), title: `${d} days` })), { value: "custom", label: "Custom" }]}
          />
          <AnimatePresence initial={false}>
            {every === "custom" && (
              <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                <div className="flex items-center gap-2 p-px text-xs text-fg-muted">
                  <Input aria-label="Days" type="number" min={1} max={MAX_DAYS} mono value={custom} onChange={(e) => setCustom(e.target.value)} className="w-24" />
                  days
                </div>
              </motion.div>
            )}
          </AnimatePresence>
        </div>
      </Field>

      <Reveal show={rotator !== "hook"}>
        <Field label="Length" hint="Letters and digits, safe inside a URL." error={tried ? lengthErr : null} htmlFor="rot-length">
          <Input id="rot-length" type="number" min={16} max={256} mono placeholder={`Default${typeof lengthDefault === "number" ? ` (${lengthDefault})` : ""}`} value={length} onChange={(e) => setLength(e.target.value)} className="w-32" />
        </Field>
      </Reveal>

      <Reveal show={rotator === "database"}>
        <div className="grid grid-cols-2 gap-3">
          <Field label="Database" error={tried ? dbErr : null}>
            <Select aria-label="Database" value={database || null} onChange={setDatabase} placeholder="Pick a database" items={databases.map((d) => ({ value: d.id, label: d.name }))} />
          </Field>
          <Field label="Login variable" hint="Holds the login name." htmlFor="rot-user">
            <Input id="rot-user" mono spellCheck={false} placeholder={defaultUserVar(req.name)} value={userVar} onChange={(e) => setUserVar(e.target.value.replace(/[\s-]/g, "_"))} />
          </Field>
        </div>
      </Reveal>

      <Reveal show={rotator === "hook"}>
        <Field label="Hook" error={tried ? hookErr : null} hint={hookKind === "url" ? "Kild POSTs each step there, signed, with an idempotency key." : "A function of this environment; it gets each step as its input."}>
          <div className="flex flex-col gap-2">
            <Segmented
              size="sm"
              aria-label="Hook kind"
              value={hookKind}
              onChange={setHookKind}
              items={[
                { value: "url", label: "Webhook" },
                { value: "fn", label: "Function", disabled: functions.length ? undefined : "This environment has no function" },
              ]}
            />
            {hookKind === "url" ? (
              <Input aria-label="Webhook URL" mono spellCheck={false} placeholder="https://rotate.example.com/kild" value={url} onChange={(e) => setUrl(e.target.value)} />
            ) : (
              <Select aria-label="Function" value={fn || null} onChange={setFn} placeholder="Pick a function" items={functions.map((f) => ({ value: f.id, label: f.name }))} />
            )}
          </div>
        </Field>
        {secret?.hookSecretSet && (
          // oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside
          <label className="flex cursor-pointer items-center gap-2 text-xs text-fg-muted">
            <Checkbox checked={regen} onChange={setRegen} label="Make a new signing secret" />
            Make a new signing secret (the hook needs the new one once applied)
          </label>
        )}
      </Reveal>

      <ErrorNote text={error} />
      <button type="submit" hidden aria-hidden tabIndex={-1} />
    </form>
  );
}
