// The small dialogs of Settings → AI: your own key for a provider, rename, and
// duplicate (secrets can't be read back, so a copy asks for its key). Opened
// from a card's buttons or its context menu; one host renders whichever is open.
import { useQueryClient } from "@tanstack/react-query";
import { Check, Eye, EyeOff, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState, useSyncExternalStore } from "react";
import { api } from "@/api/api";
import type { JsonSchema } from "@/api/types";
import { useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { toast } from "@/ui/toast";
import { aiApi, type AIProvider, type AITestResult } from "./api";
import { refreshAi } from "./actions";
import { putProvider } from "./hooks";
import { fieldsOf, KEY_PAGES, nextName } from "./logic";

type Req = { kind: "key" | "rename" | "duplicate"; p: AIProvider; names: string[] };
let current: Req | null = null;
const listeners = new Set<() => void>();
const set = (r: Req | null) => {
  current = r;
  listeners.forEach((f) => f());
};
/** names: every provider's name, to pick a free one for a copy. */
export const openAiDialog = (kind: Req["kind"], p: AIProvider, names: string[] = []) => set({ kind, p, names });

/** A password field with show/hide. */
export function SecretInput({ id, value, onChange, placeholder, autoFocus }: { id?: string; value: string; onChange(v: string): void; placeholder?: string; autoFocus?: boolean }) {
  const [shown, setShown] = useState(false);
  return (
    <div className="relative">
      <Input
        id={id}
        mono
        type={shown ? "text" : "password"}
        autoComplete="off"
        spellCheck={false}
        // oxlint-disable-next-line jsx-a11y/no-autofocus -- the dialog opens to type this
        autoFocus={autoFocus}
        placeholder={placeholder}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        className="h-8 w-full pr-9 text-xs"
      />
      <button
        type="button"
        aria-label={shown ? "Hide the key" : "Show the key"}
        aria-pressed={shown}
        onClick={() => setShown((s) => !s)}
        className="absolute top-1/2 right-1 grid size-6 -translate-y-1/2 place-items-center rounded-xs text-fg-subtle transition-[color,background-color,scale] duration-150 hover:bg-tint/[0.06] hover:text-fg active:scale-90"
      >
        {shown ? <EyeOff size={13} /> : <Eye size={13} />}
      </button>
    </div>
  );
}

/** A test's outcome: tick or cross, the message (what/why/fix), and the latency. Height springs in, so nothing jumps. */
export function TestResult({ r }: { r: AITestResult | { ok: boolean; message: string; latencyMs?: number } | null | undefined }) {
  const spring = useSpring("bouncy");
  return (
    <AnimatePresence initial={false}>
      {r && (
        <motion.div key={`${r.ok}:${r.message}`} initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
          <output className={`mt-2 flex items-start gap-2 rounded-sm px-2.5 py-2 text-xs text-pretty ${r.ok ? "bg-live/10 text-fg" : "bg-danger/10 text-fg"}`}>
            <motion.span initial={{ scale: 0.4 }} animate={{ scale: 1 }} transition={spring} className={`mt-px grid size-4 shrink-0 place-items-center rounded-full ${r.ok ? "bg-live text-bg" : "bg-danger text-bg"}`}>
              {r.ok ? <Check size={11} strokeWidth={3} /> : <X size={11} strokeWidth={3} />}
            </motion.span>
            <span className="min-w-0 flex-1">{r.message}</span>
            {r.ok && !!r.latencyMs && <span className="shrink-0 font-mono text-2xs text-fg-subtle tabular">{r.latencyMs} ms</span>}
          </output>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

export function AiDialogHost() {
  const r = useSyncExternalStore(
    (f) => {
      listeners.add(f);
      return () => listeners.delete(f);
    },
    () => current,
  );
  // Keep the last one rendered while the dialog animates out.
  const [last, setLast] = useState(r);
  if (r && r !== last) setLast(r);
  const shown = r ?? last;
  if (!shown) return null;
  const close = () => set(null);
  const props = { req: shown, open: !!r, close };
  return shown.kind === "key" ? <KeyDialog key={shown.p.id + shown.kind} {...props} /> : shown.kind === "rename" ? <RenameDialog key={shown.p.id + shown.kind} {...props} /> : <DuplicateDialog key={shown.p.id + shown.kind} {...props} />;
}

interface DialogProps {
  req: Req;
  open: boolean;
  close(): void;
}

function KeyDialog({ req: { p }, open, close }: DialogProps) {
  const qc = useQueryClient();
  const id = useId();
  const [key, setKey] = useState("");
  const [result, setResult] = useState<AITestResult | null>(null);
  const page = KEY_PAGES[p.type];
  const save = async () => {
    try {
      const r = await aiApi.setKey(p.id, key.trim());
      setResult(r);
      putProvider(qc, r.provider);
      if (r.ok) toast({ title: `Your key for ${p.name} works`, description: "Your requests to it use your key from now on.", tone: "success" });
    } catch (e) {
      setResult({ ok: false, message: errorText(e), latencyMs: 0, provider: p });
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      size="sm"
      title={`Your key for ${p.name}`}
      description="Your requests to this provider use your key instead of the shared one, and count against your own account. It is stored encrypted and never shown again."
      footer={
        <>
          <Button variant="ghost" size="sm" onClick={close}>
            {result?.ok ? "Done" : "Cancel"}
          </Button>
          <Button variant="primary" size="sm" disabled={!key.trim()} onClick={save}>
            {result && !result.ok ? "Save again" : "Save and check"}
          </Button>
        </>
      }
    >
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (key.trim()) void save();
        }}
      >
        <Field
          label="API key"
          htmlFor={id}
          hint={
            page ? (
              <>
                Create one at{" "}
                <a href={page} target="_blank" rel="noreferrer" className="underline decoration-fg-faint underline-offset-2 hover:text-fg">
                  {new URL(page).hostname}
                </a>
                .
              </>
            ) : (
              "Create one in your provider's dashboard."
            )
          }
        >
          <SecretInput id={id} value={key} onChange={setKey} placeholder="Paste your key" autoFocus />
        </Field>
      </form>
      <TestResult r={result} />
    </Dialog>
  );
}

function RenameDialog({ req: { p }, open, close }: DialogProps) {
  const qc = useQueryClient();
  const id = useId();
  const [name, setName] = useState(p.name);
  const [error, setError] = useState<string | null>(null);
  const save = async () => {
    try {
      await api.renameComponent(p.id, name.trim());
      await refreshAi(qc);
      close();
    } catch (e) {
      setError(errorText(e));
    }
  };
  const ok = !!name.trim() && name.trim() !== p.name;
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      size="sm"
      title={`Rename ${p.name}`}
      footer={
        <>
          <Button variant="ghost" size="sm" onClick={close}>
            Cancel
          </Button>
          <Button variant="primary" size="sm" disabled={!ok} onClick={save}>
            Rename
          </Button>
        </>
      }
    >
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (ok) void save();
        }}
      >
        <Field label="Name" htmlFor={id} hint="Shown in the pickers and on the Components page. Settings keep pointing at it." error={error}>
          {/* oxlint-disable-next-line jsx-a11y/no-autofocus -- the dialog opens to type this */}
          <Input id={id} autoFocus value={name} onChange={(e) => {
              setName(e.target.value);
              setError(null);
            }} className="h-8 text-[13px]" />
        </Field>
      </form>
    </Dialog>
  );
}

function DuplicateDialog({ req: { p, names }, open, close }: DialogProps) {
  const qc = useQueryClient();
  const nameId = useId();
  const keyId = useId();
  const [name, setName] = useState(() => nextName(`${p.name} copy`, names));
  const [key, setKey] = useState("");
  const [error, setError] = useState<string | null>(null);
  const create = async () => {
    try {
      const { instance } = await api.component(p.id);
      const schema: JsonSchema = instance.configSchema;
      // Secrets never come back from the server: copy the rest, ask for the key.
      const config = Object.fromEntries(Object.entries(instance.config).filter(([k]) => !schema.properties?.[k]?.["x-secret"]));
      const f = fieldsOf(schema);
      if (f.key && key.trim()) config[f.key] = key.trim();
      const made = await api.createComponent({ component: p.component, name: name.trim(), config, icon: instance.icon });
      close();
      toast({ title: `${made.name} created`, description: key.trim() || !f.key ? "Checking that it answers…" : "Add its API key with Edit… before it can answer.", tone: "success" });
      await refreshAi(qc);
    } catch (e) {
      setError(errorText(e));
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      size="sm"
      title={`Duplicate ${p.name}`}
      description="A new provider with the same base URL, models and options. Keys are never read back, so paste the key the copy should use."
      footer={
        <>
          <Button variant="ghost" size="sm" onClick={close}>
            Cancel
          </Button>
          <Button variant="primary" size="sm" disabled={!name.trim()} onClick={create}>
            Duplicate
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (name.trim()) void create();
        }}
      >
        <Field label="Name" htmlFor={nameId} error={error}>
          {/* oxlint-disable-next-line jsx-a11y/no-autofocus -- the dialog opens to type this */}
          <Input id={nameId} autoFocus value={name} onChange={(e) => {
              setName(e.target.value);
              setError(null);
            }} className="h-8 text-[13px]" />
        </Field>
        <Field label="API key" htmlFor={keyId} hint="Leave empty to add it later with Edit….">
          <SecretInput id={keyId} value={key} onChange={setKey} placeholder="Paste the key" />
        </Field>
        {/* Enter in either field submits */}
        <button type="submit" tabIndex={-1} aria-hidden className="sr-only" />
      </form>
    </Dialog>
  );
}
