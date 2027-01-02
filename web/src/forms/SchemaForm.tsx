// Schema-driven form for component and resource configuration
// (docs/04-component-system.md "Two config schemas"). A custom renderer, not
// rjsf: rjsf's theme layer would fight the design system, ships ~100 kB for
// features the schema linter forbids anyway (deep oneOf, if/then), and our
// hints (x-ui.group/order/advanced, x-secret, x-action) map one-to-one onto a few
// hundred lines. Layout follows rjsf's ui:order/ui:widget and JSON Forms'
// Group/Categorization ideas, expressed as x-ui hints on the schema itself.
import { ChevronRight, Eye, EyeOff, KeyRound, Plus, PlugZap, RotateCcw } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { createContext, use, useEffect, useId, useRef, useState, type ReactNode } from "react";
import type { AppliedDomain, JsonSchema, RouteError, RoutePort, SchemaGroupMeta } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { revealAndFlash } from "@/settings/flash";
import { settingNode } from "@/settings/SettingLink";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Button, IconButton } from "@/ui/button";
import { Field, FieldTitle, HintMode, Input, Textarea } from "@/ui/input";
import { FitSegmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Slider } from "@/ui/slider";
import { Switch } from "@/ui/switch";
import { explainCron } from "./cron";
import { jsonText, parseJsonField, sameJson } from "./json";
import {
  isVisible,
  sections,
  secretIsSet,
  shallowDefaults,
  snapTo,
  stepOf,
  suggestionsOf,
  summarize,
  validateAll,
  type FieldSpec,
  type FormSection,
} from "./validate";
import { DocsLink, Reveal, SchemaIcon, Section } from "./widgets/common";
import { Connection } from "./widgets/Connection";
import { CronField } from "./widgets/CronField";
import { Domains } from "./widgets/Domains";
import { StaticProxyField } from "@/static/ProxyField";
import { SystemField } from "@/vm/SystemPicker";
import { StringList } from "./widgets/StringList";
import { BytesSlider, RateSlider, Unit, UnitText, type Common } from "./widgets/units";
import { Truncated } from "@/ui/tooltip";
import type { PublishCheck } from "@/publishing/api";
import { BuildListField } from "@/buildlists/BuildListField";
import { BuildCacheField } from "@/cache/BuildCacheField";
import { CheckList } from "@/publishing/Checks";
import type { PortContext } from "@/ports/logic";
import { ReleaseField } from "@/release/ReleaseField";
import { PlacementField, ReplicasFromRegions } from "@/nodes/Placement";
import { SwapField } from "@/nodes/SwapField";
import { GpuField } from "@/gpu/GpuField";
import { regionSum } from "@/nodes/placement-logic";

type Value = Record<string, unknown>;
export interface TestResult {
  ok: boolean;
  message: string;
  /** Every check it ran, with the fix of those that failed. */
  steps?: PublishCheck[] | null;
}

export interface SchemaFormProps {
  schema: JsonSchema;
  value: Value | undefined;
  onChange: (v: Value) => void;
  /** Shown as "Test connection" when the schema or one of its fields has x-action: "test". */
  onTest?: (v: Value) => Promise<TestResult>;
  readOnly?: boolean;
  /** Top-level fields that something else decides: shown, not editable, with why on hover. */
  locked?: { keys: readonly string[]; why: string };
  /** Show every error now (after a save attempt), not only on touched fields. */
  showErrors?: boolean;
  className?: string;
  /** Facts widgets need about the thing being configured (the domains widget names generated domains after it). */
  context?: FormContext;
  /** Extra content at the top of a section (`end`: under its basic fields, so a card that a field reveals never moves that field), by x-ui.group name; a group with no fields gets a section of its own. */
  slots?: Record<string, { meta?: SchemaGroupMeta; node: ReactNode; summary?: string; end?: boolean }>;
  /** A top-level field to open, scroll to and light up (a /components/<id>#<field> link). */
  focus?: string;
  /** JSON pointers of secrets that are stored but never sent back (the API's secretsSet), so they read "Set · hidden". */
  secretsSet?: string[] | null;
}

const StoredSecrets = createContext<readonly string[]>([]);

export interface FormContext {
  name?: string;
  /** The service's PORT: where its web domains go unless they set a target port. */
  httpPort?: number;
  /** What its router can't serve now (D78), shown on the matching domain rows. */
  routeErrors?: RouteError[];
  /** Its public TCP/UDP ports' states (D98), shown on the port rows. */
  routePorts?: RoutePort[];
  /** What a public port on another server needs to know of it (D436 to D438). */
  ports?: PortContext;
  /** The web domains it has without the staged edits, so that a row can tell which are not deployed. */
  applied?: AppliedDomain[];
  /** The resource, for actions such as Test connection. */
  resourceId?: string;
  /** "function": its web domains go to the function's handler, not a port. */
  target?: "function";
  /** A function's runner component (f/deno). */
  runner?: string;
  /** An isolate function (no TCP/UDP ports, no private hostname). */
  isolate?: boolean;
  /** A function whose runner streams its answers. */
  streams?: boolean;
  /** Its environment: the domains widget reads the publishers there (D126). */
  envId?: string;
  /** The builder chosen in this form, saved or not. */
  builder?: unknown;
}

export function SchemaForm({ schema, value, onChange, onTest, readOnly, locked, showErrors, className, context, slots, focus, secretsSet }: SchemaFormProps) {
  const v = value ?? {};
  const list = sections(schema);
  for (const [name, slot] of Object.entries(slots ?? {}))
    if (!list.some((g) => g.name === name)) list.push({ name, meta: slot.meta ?? schema["x-ui"]?.groups?.[name], basic: [], advanced: [] });
  list.sort((a, b) => (a.name === "" ? -1 : b.name === "" ? 1 : (a.meta?.order ?? Number.MAX_SAFE_INTEGER) - (b.meta?.order ?? Number.MAX_SAFE_INTEGER)));
  const errors = validateAll(schema, v);
  const testable = [schema, ...Object.values(schema.properties ?? {})].some((s) => s["x-action"] === "test");
  const seen = shallowDefaults(schema, v);
  // Regions count the replicas themselves (D356): the replicas field and the section's summary then show their sum.
  const placed = regionSum(v.placement);
  if (placed !== undefined) seen.replicas = placed;
  const [touched, setTouched] = useState<Set<string>>(() => new Set());

  const set = (key: string, next: unknown) => onChange({ ...v, [key]: next });
  const touch = (key: string) => setTouched((t) => (t.has(key) ? t : new Set(t).add(key)));
  const errorOf = (key: string) => ((showErrors || touched.has(key)) && errors[key]) || undefined;
  const failing = (fs: FieldSpec[]) => fs.some((f) => errors[f.key] && (showErrors || touched.has(f.key)));

  const fields = (specs: FieldSpec[]) =>
    specs.map((f) => {
      const held = !!locked?.keys.includes(f.key);
      const el = (
        <FieldAnchor key={f.key} focused={focus === f.key} title={held ? locked!.why : undefined}>
          {f.widget === "placement" ? (
            <PlacementField
              schema={f.schema}
              value={v[f.key]}
              replicas={Number(seen.replicas) || 1}
              max={schema.properties?.replicas?.maximum ?? 10}
              envId={context?.envId}
              readOnly={readOnly || held}
              onChange={(x, replicas) => onChange({ ...v, [f.key]: x, ...(replicas !== undefined && { replicas }) })}
            />
          ) : f.widget === "gpu" ? (
            <GpuField schema={f.schema} value={v[f.key]} replicas={Number(seen.replicas) || 1} envId={context?.envId} resourceId={context?.resourceId} readOnly={readOnly || held} onChange={(x) => set(f.key, x)} />
          ) : f.key === "replicas" && placed !== undefined ? (
            <ReplicasFromRegions schema={f.schema} placement={v.placement} />
          ) : (
          <SchemaField
            spec={f}
            value={v[f.key]}
            error={errorOf(f.key)}
            readOnly={readOnly || held}
            onChange={(x) => set(f.key, x)}
            onBlur={() => touch(f.key)}
            showErrors={showErrors}
            context={context}
          />
          )}
        </FieldAnchor>
      );
      return f.schema["x-ui"]?.showIf ? (
        <Reveal key={f.key} show={isVisible(f.schema, seen)}>
          {el}
        </Reveal>
      ) : (
        el
      );
    });
  // A named group whose fields are all advanced (Simulation) shows them directly: folding the section already hides them.
  const body = (g: FormSection) => {
    const direct = g.name !== "" && !g.basic.length;
    return (
      <>
        {!slots?.[g.name]?.end && slots?.[g.name]?.node}
        {fields(direct ? g.advanced : g.basic)}
        {slots?.[g.name]?.end && slots[g.name]!.node}
        {!direct && g.advanced.length > 0 && (
          <AdvancedToggle count={g.advanced.length} hasErrors={failing(g.advanced)} forceOpen={g.advanced.some((f) => f.key === focus)}>
            {fields(g.advanced)}
          </AdvancedToggle>
        )}
      </>
    );
  };

  return (
    <StoredSecrets value={secretsSet ?? []}>
    <div className={cn("flex flex-col gap-5", className)}>
      {list.map((g) =>
        g.name === "" ? (
          <div key="_" className="flex flex-col gap-1">
            {body(g)}
          </div>
        ) : (
          <Section
            key={g.name}
            name={g.name}
            meta={g.meta ?? {}}
            summary={slots?.[g.name]?.summary ?? summarize([...g.basic, ...g.advanced], seen)}
            hasErrors={failing([...g.basic, ...g.advanced])}
            forceOpen={[...g.basic, ...g.advanced].some((f) => f.key === focus)}
          >
            {body(g)}
          </Section>
        ),
      )}
      {onTest && testable && <TestConnection value={v} onTest={onTest} invalid={Object.keys(errors).length > 0} />}
    </div>
    </StoredSecrets>
  );
}

/** A field's box, so a link can find it (data-field) and light it up once it is on screen. */
function FieldAnchor({ focused, title, children }: { focused: boolean; title?: string; children: ReactNode }) {
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const el = ref.current;
    if (!focused || !el) return;
    // A frame later: sections and Advanced have opened and the sheet has laid out.
    const raf = requestAnimationFrame(() => revealAndFlash(el, el.querySelector<HTMLElement>("input, textarea, select, [role=switch], [role=slider], [role=combobox]"), true));
    return () => cancelAnimationFrame(raf);
  }, [focused]);
  return (
    <div ref={ref} title={title} className="rounded-md empty:hidden">
      {children}
    </div>
  );
}

/** A section's (or the form's) x-ui.advanced fields, folded behind one row. Opens by itself when one has an error or a link points into it. */
function AdvancedToggle({ count, hasErrors, forceOpen, children }: { count: number; hasErrors: boolean; forceOpen?: boolean; children: ReactNode }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("snappy");
  const shown = open || hasErrors || !!forceOpen;
  return (
    <div className="flex flex-col">
      <button
        type="button"
        aria-expanded={shown}
        onClick={() => setOpen((s) => !s)}
        className="group -mx-1 flex h-7 items-center gap-1.5 self-start rounded-xs px-1 text-xs font-medium text-fg-muted transition-[color,scale] duration-150 ease-out hover:text-fg active:scale-[0.97] k-ring"
      >
        <ChevronRight size={14} className={cn("transition-[rotate] duration-[calc(220ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.4,0.64,1)]", shown && "rotate-90")} />
        Advanced
        <span className="text-fg-subtle tabular">{count}</span>
        {hasErrors && <span className="size-1.5 rounded-full bg-danger" aria-label="Has errors" />}
      </button>
      <AnimatePresence initial={false}>
        {shown && (
          <motion.div
            key="adv"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="flex flex-col gap-1 pt-2">{children}</div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function humanize(key: string) {
  const s = key.replace(/[_-]+/g, " ").replace(/([a-z])([A-Z])/g, "$1 $2").trim();
  return s.charAt(0).toUpperCase() + s.slice(1).toLowerCase();
}

function SchemaField({
  spec,
  value,
  error,
  readOnly,
  onChange,
  onBlur,
  showErrors,
  context,
}: {
  spec: FieldSpec;
  value: unknown;
  error?: string;
  readOnly?: boolean;
  onChange: (v: unknown) => void;
  onBlur: () => void;
  showErrors?: boolean;
  context?: FormContext;
}) {
  const id = useId();
  const s = spec.schema;
  const ui = s["x-ui"];
  const empty = value === undefined || value === "" || (Array.isArray(value) && !value.length);
  const [adding, setAdding] = useState(false);
  const label: ReactNode = (
    <>
      {s.title ?? humanize(spec.key)}
      {spec.required && (
        <span aria-label="required" className="ml-0.5 text-fg-subtle">
          *
        </span>
      )}
    </>
  );
  const text = ui?.help ?? s.description;
  const tipHints = use(HintMode) === "tip";
  const cron = spec.widget === "cron" && typeof value === "string" && value ? explainCron(value) : null;
  const hint: ReactNode =
    cron?.ok ? (
      <span className="text-fg-muted">{cron.text}</span>
    ) : ui?.docs ? (
      <>
        {settingNode(text)} <DocsLink href={ui.docs}>Learn more</DocsLink>
      </>
    ) : (
      settingNode(text)
    );

  if (ui?.addLabel && empty && !adding)
    return (
      <div className="pb-2">
        <button
          type="button"
          disabled={readOnly}
          onClick={() => setAdding(true)}
          className="-mx-1 inline-flex h-6 items-center gap-1 rounded-xs px-1 text-xs text-fg-muted transition-[color,scale] duration-150 ease-out hover:text-fg active:scale-[0.97] k-ring"
        >
          <Plus size={12} aria-hidden />
          {ui.addLabel}
        </button>
        {text && <span className="ml-1 text-2xs text-fg-subtle">{settingNode(text)}</span>}
      </div>
    );

  if (spec.widget === "switch") {
    // Apple's settings rows: the switch leads, title and one line of explanation follow (HIG, "Toggles").
    return (
      <div className="flex min-h-10 items-start gap-3 py-1.5">
        <Switch id={id} checked={!!(value ?? s.default)} disabled={readOnly} onCheckedChange={(c) => onChange(c)} className="mt-px" />
        <div className="min-w-0">
          {tipHints ? (
            <FieldTitle label={label} hint={text || ui?.docs ? hint : undefined} htmlFor={id} className="block text-[13px] leading-[18px] text-fg" />
          ) : (
            <>
              <label htmlFor={id} className="block text-[13px] leading-[18px] text-fg">
                {label}
              </label>
              {(text || ui?.docs) && <div className="text-2xs leading-4 text-fg-subtle">{hint}</div>}
            </>
          )}
        </div>
      </div>
    );
  }

  if (spec.widget === "buildcache") return <BuildCacheField id={id} value={value} onChange={onChange} readOnly={readOnly} label={label} hint={hint} builder={context?.builder} resourceId={context?.resourceId} name={context?.name ?? "this service"} />;

  if (spec.widget === "buildlist") return <BuildListField value={value} onChange={onChange} readOnly={readOnly} label={label} hint={hint} resourceId={context?.resourceId} envId={context?.envId} />;

  if (spec.widget === "domains")
    return (
      <div className="flex flex-col gap-1.5 pb-3">
        <span className="text-xs font-medium text-fg-muted">{label}</span>
        <Domains value={value} onChange={onChange} serviceName={context?.name ?? "app"} servicePort={context?.httpPort} routeErrors={context?.routeErrors} routePorts={context?.routePorts} ports={context?.ports} applied={context?.applied} resourceId={context?.resourceId} target={context?.target} runner={context?.runner} isolate={context?.isolate} streams={context?.streams} envId={context?.envId} disabled={readOnly} />
      </div>
    );

  if (spec.widget === "release") return <ReleaseField value={value} onChange={onChange} readOnly={readOnly} resourceId={context?.resourceId} />;

  if (spec.widget === "staticProxy")
    return (
      <Field label={label} hint={hint} error={error}>
        <StaticProxyField value={value} onChange={onChange} envId={context?.envId} resourceId={context?.resourceId} disabled={readOnly} />
      </Field>
    );

  if (spec.widget === "vmImage")
    return (
      <Field label={label} hint={hint} error={error}>
        <SystemField envId={context?.envId} value={String(value ?? "")} readOnly={readOnly} onChange={onChange} />
      </Field>
    );

  if (spec.widget === "swap")
    return (
      <Field label={label} hint={hint} error={error} htmlFor={id}>
        <SwapField id={id} title={s.title ?? spec.key} value={value} resourceId={context?.resourceId} readOnly={readOnly} disabled={readOnly} aria-invalid={!!error || undefined} onChange={onChange} onBlur={onBlur} />
      </Field>
    );

  if (spec.widget === "json") return <JsonField id={id} spec={spec} label={label} hint={hint} error={error} value={value} readOnly={readOnly} onChange={onChange} onBlur={onBlur} />;

  if (spec.widget === "object" && s.properties) {
    return (
      <fieldset className="my-1 rounded-md border border-line p-3">
        <legend className="px-1 text-xs font-medium text-fg-muted">{label}</legend>
        <SchemaForm
          schema={s}
          value={(value as Value) ?? {}}
          onChange={(x) => onChange(x)}
          readOnly={readOnly}
          showErrors={showErrors}
        />
      </fieldset>
    );
  }

  return (
    <Field label={label} hint={hint} error={error} htmlFor={id}>
      <Widget id={id} spec={spec} value={value} readOnly={readOnly} invalid={!!error} onChange={onChange} onBlur={onBlur} autoFocus={adding} />
    </Field>
  );
}

/**
 * An object as JSON text (x-ui.widget "json"): parsed on every change; invalid
 * text keeps its error on the field's reserved line and never reaches onChange;
 * empty text clears the value.
 */
function JsonField({
  id,
  spec,
  label,
  hint,
  error,
  value,
  readOnly,
  onChange,
  onBlur,
}: {
  id: string;
  spec: FieldSpec;
  label: ReactNode;
  hint: ReactNode;
  error?: string;
  value: unknown;
  readOnly?: boolean;
  onChange: (v: unknown) => void;
  onBlur: () => void;
}) {
  const shown = jsonText(value);
  const [text, setText] = useState(shown);
  const [bad, setBad] = useState<string | null>(null);
  // Follow outside changes (discard, reset) unless the text being typed already means that value.
  const [last, setLast] = useState(shown);
  if (shown !== last) {
    setLast(shown);
    if (!sameJson(text, value)) {
      setText(shown);
      setBad(null);
    }
  }
  const shownError = bad ?? error;
  return (
    <Field label={label} hint={hint} error={shownError && <span title={shownError}>{shownError}</span>} htmlFor={id}>
      <Textarea
        id={id}
        mono
        spellCheck={false}
        disabled={readOnly}
        aria-invalid={!!shownError || undefined}
        placeholder={spec.schema["x-ui"]?.placeholder}
        rows={4}
        className="min-h-24 text-xs"
        value={text}
        onBlur={onBlur}
        onChange={(e) => {
          const t = e.target.value;
          setText(t);
          const r = parseJsonField(t, spec.schema.type);
          if ("error" in r) return setBad(r.error);
          setBad(null);
          onChange(r.value);
        }}
      />
    </Field>
  );
}

function Widget({
  id,
  spec,
  value,
  readOnly,
  invalid,
  onChange,
  onBlur,
  autoFocus,
}: {
  id: string;
  spec: FieldSpec;
  value: unknown;
  readOnly?: boolean;
  invalid: boolean;
  onChange: (v: unknown) => void;
  onBlur: () => void;
  autoFocus?: boolean;
}) {
  const storedSecrets = use(StoredSecrets);
  const s = spec.schema;
  const ui = s["x-ui"];
  const ph = ui?.placeholder ?? (s.default !== undefined && s.default !== "" ? String(s.default) : undefined);
  const common = { id, disabled: readOnly, onBlur, "aria-invalid": invalid || undefined, placeholder: ph };
  const unit = s["x-ui"]?.unit;
  const isNum = s.type === "number" || s.type === "integer";

  switch (spec.widget) {
    case "textarea":
    case "code":
      return (
        <Textarea
          {...common}
          mono={spec.widget === "code"}
          spellCheck={spec.widget !== "code"}
          // Code starts one line tall like an input; it grows with its lines and the corner handle drags it taller.
          rows={spec.widget === "code" ? 1 : undefined}
          className={spec.widget === "code" ? "min-h-8" : undefined}
          value={(value as string) ?? ""}
          onChange={(e) => onChange(e.target.value)}
        />
      );
    case "password":
      return <PasswordInput {...common} value={(value as string) ?? ""} onChange={onChange} />;
    case "secret":
      return <SecretInput {...common} value={value} onChange={onChange} stored={storedSecrets.includes(`/${spec.key}`)} lines={s["x-ui"]?.widget === "textarea"} />;
    case "number":
      return (
        <div className="relative">
          <Input
            {...common}
            type="number"
            inputMode="decimal"
            min={s.minimum}
            max={s.maximum}
            step={s.type === "integer" ? 1 : "any"}
            className={cn("tabular", unit && "pr-12")}
            value={value === undefined || value === null ? "" : String(value)}
            onChange={(e) => onChange(e.target.value === "" ? undefined : Number(e.target.value))}
          />
          {unit && <Unit>{unit}</Unit>}
        </div>
      );
    case "slider": {
      if (s.minimum === undefined || s.maximum === undefined) break;
      const step = stepOf(s);
      const lo = s.minimum;
      const hi = s.maximum;
      return (
        <Slider
          aria-label={s.title ?? spec.key}
          // The thumb overhangs the track ends by half its width; keep it inside clipped panels.
          className="pl-[7px]"
          value={typeof value === "number" ? value : ((s.default as number) ?? lo)}
          min={lo}
          max={hi}
          step={step}
          unit={unit}
          onChange={(x) => !readOnly && onChange(snapTo(x, step, lo, hi))}
        />
      );
    }
    case "rate":
      return <RateSlider {...common} title={s.title ?? spec.key} max={s.maximum} value={value} readOnly={readOnly} onChange={onChange} />;
    case "richselect": {
      const meta = new Map((ui?.options ?? []).map((o) => [o.value, o]));
      return (
        <Select
          aria-label={s.title ?? spec.key}
          disabled={readOnly}
          value={value === undefined ? (s.default === undefined ? "" : String(s.default)) : String(value)}
          onChange={(x) => onChange(isNum ? Number(x) : x)}
          placeholder={ph ?? "Choose…"}
          className="w-full"
          items={(s.enum ?? []).map((o) => {
            const m = meta.get(String(o));
            return {
              value: String(o),
              label: m?.label ?? String(o),
              description: m?.description,
              badge: m?.badge,
              badgeTone: m?.badgeTone,
              icon: m?.icon ? <SchemaIcon name={m.icon} size={14} /> : undefined,
              extra: m?.docs ? <DocsLink href={m.docs} className="text-fg-subtle" /> : undefined,
            };
          })}
        />
      );
    }
    case "stringlist":
      return <StringList id={id} value={value} disabled={readOnly} invalid={invalid} placeholder={ph} onChange={onChange} />;
    case "cron":
      return <CronField id={id} value={value} disabled={readOnly} invalid={invalid} placeholder={ph} onBlur={onBlur} onChange={onChange} />;
    case "connection":
      return (
        <Connection
          id={id}
          title={s.title ?? spec.key}
          icon={ui?.icon}
          value={value}
          disabled={readOnly}
          invalid={invalid}
          placeholder={ph}
          onBlur={onBlur}
          onChange={onChange}
        />
      );
    case "segmented":
      return (
        <FitSegmented
          aria-label={s.title ?? spec.key}
          value={value === undefined ? "" : String(value)}
          onChange={(x) => onChange(isNum ? Number(x) : x)}
          disabled={readOnly}
          placeholder={ph ?? "Choose…"}
          items={(s.enum ?? []).map((o) => ({ value: String(o), label: ui?.options?.find((x) => x.value === String(o))?.label ?? String(o) }))}
        />
      );
    case "select":
      return (
        <Select
          value={value === undefined ? "" : String(value)}
          onChange={(x) => onChange(isNum ? Number(x) : x)}
          placeholder={ph ?? "Choose…"}
          items={(s.enum ?? []).map((o) => ({ value: String(o), label: String(o) }))}
        />
      );
    case "bytes":
      if (isNum && s.minimum !== undefined && s.maximum !== undefined)
        return <BytesSlider {...common} title={s.title ?? spec.key} min={s.minimum} max={s.maximum} value={value} readOnly={readOnly} onChange={onChange} />;
      return <UnitText {...common} kind="bytes" numeric={isNum} value={value} onChange={onChange} />;
    case "duration":
      return <UnitText {...common} kind={spec.widget} numeric={isNum} value={value} onChange={onChange} />;
    case "list":
      return (
        <Textarea
          {...common}
          mono
          placeholder={ph ?? "One per line"}
          value={Array.isArray(value) ? value.join("\n") : ""}
          onChange={(e) => onChange(e.target.value.split("\n").filter((l, i, a) => l !== "" || i < a.length - 1))}
        />
      );
  }
  const examples = suggestionsOf(s);
  if (examples.length && !unit)
    return (
      <AutocompleteInput
        {...common}
        autoFocus={autoFocus}
        mono
        items={examples}
        value={(value as string) ?? ""}
        onChange={(v) => onChange(v === "" ? undefined : v)}
      />
    );
  return (
    <div className="relative">
      <Input
        {...common}
        autoFocus={autoFocus}
        mono={s.format === "uri" || s.format === "hostname"}
        spellCheck={false}
        type={s.format === "email" ? "email" : s.format === "uri" ? "url" : "text"}
        className={unit ? "pr-12" : undefined}
        value={(value as string) ?? ""}
        onChange={(e) => onChange(e.target.value === "" ? undefined : e.target.value)}
      />
      {unit && <Unit>{unit}</Unit>}
    </div>
  );
}

/** lines: for secrets of several lines (keys, a kubeconfig), whose line breaks a one-line input would drop. */
function PasswordInput({ value, onChange, lines, ...common }: Common & { value: string; onChange: (v: unknown) => void; lines?: boolean }) {
  const [shown, setShown] = useState(false);
  return (
    <div className="relative">
      {lines ? (
        <Textarea
          {...common}
          mono
          autoComplete="off"
          autoCorrect="off"
          autoCapitalize="off"
          spellCheck={false}
          className={cn("field-sizing-fixed h-24 pr-9 break-all", !shown && "[-webkit-text-security:disc]")}
          value={value}
          onChange={(e) => onChange(e.target.value)}
        />
      ) : (
        <Input
          {...common}
          type={shown ? "text" : "password"}
          autoComplete="off"
          spellCheck={false}
          className="pr-9"
          value={value}
          onChange={(e) => onChange(e.target.value)}
        />
      )}
      <IconButton
        label={shown ? "Hide" : "Show"}
        icon={shown ? EyeOff : Eye}
        size="icon-sm"
        className="absolute top-0.5 right-0.5 size-7"
        onClick={() => setShown((x) => !x)}
      />
    </div>
  );
}

/**
 * x-secret: never shows the stored value. "Set" or "Not set", and Replace to type a new one.
 * stored: the server holds one it does not send back; leaving the field empty keeps it (absent, not "").
 */
function SecretInput({ value, onChange: change, stored, lines, ...common }: Common & { value: unknown; onChange: (v: unknown) => void; stored?: boolean; lines?: boolean }) {
  const [original] = useState(value);
  const [replacing, setReplacing] = useState(false);
  const set = secretIsSet(original) || !!stored;
  const onChange = (v: unknown) => change(stored && !secretIsSet(original) && v === "" ? undefined : v);
  if (!replacing && set)
    return (
      <div className="flex h-8 items-center gap-2 rounded-sm bg-surface-2 px-2.5 shadow-[0_0_0_1px_var(--color-line)]">
        <KeyRound size={13} className="text-live" />
        <span className="flex-1 font-mono text-xs text-fg-muted">Set · hidden</span>
        <Button
          size="xs"
          variant="ghost"
          disabled={common.disabled}
          onClick={() => {
            setReplacing(true);
            onChange("");
          }}
        >
          Replace
        </Button>
      </div>
    );
  return (
    <div className="flex items-center gap-1.5">
      <div className="flex-1">
        <PasswordInput
          {...common}
          lines={lines}
          placeholder={set ? "New value" : "Not set"}
          value={typeof value === "string" ? value : ""}
          onChange={onChange}
        />
      </div>
      {set && (
        <IconButton
          label="Keep the current value"
          icon={RotateCcw}
          size="icon-sm"
          onClick={() => {
            setReplacing(false);
            onChange(original);
          }}
        />
      )}
    </div>
  );
}

function TestConnection({ value, onTest, invalid }: { value: Value; onTest: (v: Value) => Promise<TestResult>; invalid: boolean }) {
  const [result, setResult] = useState<(TestResult & { for: string }) | null>(null);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const found = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (result?.steps?.length) found.current?.scrollIntoView?.({ block: "nearest", behavior: reduce ? "auto" : "smooth" });
  }, [result, reduce]);
  const key = JSON.stringify(value);
  const stale = result && result.for !== key;
  // With steps the reason stands in its row below: here only where to look.
  const failed = result?.steps?.filter((s) => s.state === "error").map((s) => s.what);
  const text = !result?.ok && failed?.length ? `Failed: ${failed.join(", ")}` : result?.message || (result?.ok ? "Connected" : "Failed");
  return (
    <>
      {/* In reach however long the form is: what is tested is often at its top. -bottom-4 is the sheet's padding. */}
      <div data-bottom-bar="" className="sticky -bottom-4 z-10 -my-2 flex min-h-12 items-center gap-3 bg-surface before:pointer-events-none before:absolute before:inset-x-0 before:bottom-full before:h-4 before:bg-linear-to-t before:from-surface before:to-transparent">
        <Button
          variant="outline"
          size="sm"
          icon={PlugZap}
          disabled={invalid}
          title={invalid ? "Fix the errors above first" : undefined}
          onClick={async () => {
            try {
              const r = await onTest(value);
              setResult({ ...r, for: key });
            } catch (e) {
              setResult({ ok: false, message: errorText(e), for: key });
            }
          }}
        >
          Test connection
        </Button>
        <AnimatePresence mode="popLayout" initial={false}>
          {result && (
            <motion.output
              key={`${result.ok}${result.message}`}
              initial={{ opacity: 0, scale: 0.96, x: -4 }}
              animate={{ opacity: stale ? 0.5 : 1, scale: 1, x: 0 }}
              exit={{ opacity: 0, scale: 0.98 }}
              transition={spring}
              className={cn("flex min-w-0 items-center gap-1.5 text-xs", result.ok ? "text-live" : "text-danger")}
            >
              <span className={cn("size-1.5 shrink-0 rounded-full", result.ok ? "bg-live" : "bg-danger")} />
              <Truncated>{text}</Truncated>
              {stale && <span className="shrink-0 text-fg-subtle">· changed since</span>}
            </motion.output>
          )}
        </AnimatePresence>
      </div>
      {!!result?.steps?.length && (
        <div ref={found} className={cn("-mt-3 scroll-mt-12 scroll-mb-4 transition-opacity duration-200", stale && "opacity-50")}>
          <CheckList checks={result.steps} label="What the test found" detail />
        </div>
      )}
    </>
  );
}
