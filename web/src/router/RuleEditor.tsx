// One rule's form: name, "When" (tests joined by All or Any; nested groups
// are edited as JSON) and "Then" (the action and its fields). Every change
// goes straight into the tab's draft; the server checks it as you type.
import { Plus, Trash2, X } from "lucide-react";
import type { Resource } from "@/api/types";
import { Button } from "@/ui/button";
import { Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import type { Action, ActionType, Cond, Field, HeaderOp, Op, Rule } from "./api";
import { ChallengeFields, RateLimitFields } from "./GateFields";
import { actionDefaults, actionLabel, fieldLabel, flatten, keyed, listOp, opLabel, opsFor, unflatten } from "./logic";

const fields = Object.keys(fieldLabel) as Field[];
const actions = Object.keys(actionLabel) as ActionType[];
const actionHelp: Record<ActionType, string> = {
  block: "Answer with an error; the app never sees it",
  redirect: "Send the client elsewhere",
  respond: "Answer with a fixed status and body",
  rewrite: "Change the path the app receives",
  headers: "Set or remove request or response headers",
  cache: "Override Cache-Control (what a CDN obeys)",
  route: "Send the request to another service or a function",
  rate_limit: "Limit how often a client may call (429, a challenge or a short wait)",
  challenge: "Ask visitors to prove they are human first (Cap)",
};

const label = "w-16 shrink-0 pt-1.5 text-2xs font-medium text-fg-muted uppercase tracking-wide";

export function RuleEditor({ rule, onChange, services, onDelete, envId, projectId }: { rule: Rule; onChange(r: Rule): void; services: Resource[]; onDelete(): void; envId?: string; projectId?: string }) {
  const flat = flatten(rule.when);
  const setFlat = (tests: Cond[], mode = flat?.mode ?? "all") => onChange({ ...rule, when: unflatten({ mode, tests }) });
  const setThen = (a: Partial<Action>) => onChange({ ...rule, then: { ...rule.then, ...a } });
  const a = rule.then;
  return (
    <div className="flex flex-col gap-3 border-t border-line px-4 pt-3 pb-4">
      <div className="flex items-start gap-3">
        <span className={label}>Name</span>
        <Input value={rule.name ?? ""} placeholder={rule.id} maxLength={80} onChange={(e) => onChange({ ...rule, name: e.target.value })} className="flex-1" aria-label="Rule name" />
      </div>

      <div className="flex items-start gap-3">
        <span className={label}>When</span>
        <div className="flex flex-1 flex-col gap-2">
          {!flat ? (
            <p className="text-xs text-fg-muted">This condition nests groups; edit it in the JSON view.</p>
          ) : (
            <>
              {flat.tests.length > 1 && (
                <Segmented
                  size="sm"
                  aria-label="Combine conditions"
                  value={flat.mode}
                  onChange={(m) => setFlat(flat.tests, m)}
                  items={[
                    { value: "all", label: "All of these" },
                    { value: "any", label: "Any of these" },
                  ]}
                  className="self-start"
                />
              )}
              {flat.tests.length === 0 && <p className="pt-1.5 text-xs text-fg-muted">Every request.</p>}
              {flat.tests.map((t, i) => (
                <TestRow
                  key={i}
                  test={t}
                  onChange={(nt) => setFlat(flat.tests.map((x, j) => (j === i ? nt : x)))}
                  onRemove={() => setFlat(flat.tests.filter((_, j) => j !== i))}
                />
              ))}
              <Button size="xs" variant="ghost" icon={Plus} className="self-start" onClick={() => setFlat([...flat.tests, { field: "path", op: "prefix", value: "/" }])}>
                Condition
              </Button>
            </>
          )}
        </div>
      </div>

      <div className="flex items-start gap-3">
        <span className={label}>Then</span>
        <div className="flex flex-1 flex-col gap-2">
          <Select<ActionType>
            aria-label="Action"
            value={a.type}
            onChange={(t) => onChange({ ...rule, then: actionDefaults(t, a) })}
            items={actions.map((t) => ({ value: t, label: actionLabel[t], description: actionHelp[t] }))}
          />
          {a.type === "rate_limit" ? (
            <RateLimitFields a={a} set={setThen} />
          ) : a.type === "challenge" ? (
            <ChallengeFields a={a} set={setThen} when={rule.when} envId={envId} projectId={projectId} />
          ) : (
            <ActionFields a={a} set={setThen} services={services} />
          )}
        </div>
      </div>

      <div className="flex justify-end">
        <Button size="sm" variant="ghost" icon={Trash2} onClick={onDelete}>
          Delete rule…
        </Button>
      </div>
    </div>
  );
}

function TestRow({ test, onChange, onRemove }: { test: Cond; onChange(c: Cond): void; onRemove(): void }) {
  const f = test.field ?? "path";
  const ops = opsFor(f);
  const op = test.op && ops.includes(test.op) ? test.op : ops[0]!;
  return (
    <div className="flex flex-wrap items-center gap-1.5">
      <Select<Field>
        aria-label="Field"
        value={f}
        onChange={(nf) => onChange({ field: nf, op: opsFor(nf).includes(op) ? op : opsFor(nf)[0], value: test.value, values: test.values, not: test.not, key: keyed(nf) ? test.key : undefined })}
        items={fields.map((x) => ({ value: x, label: fieldLabel[x] }))}
        className="w-36"
      />
      {keyed(f) && <Input value={test.key ?? ""} placeholder="Name" onChange={(e) => onChange({ ...test, key: e.target.value })} className="w-28" mono aria-label="Name" />}
      <Select<"is" | "not">
        aria-label="Negate"
        value={test.not ? "not" : "is"}
        onChange={(v) => onChange({ ...test, not: v === "not" || undefined })}
        items={[
          { value: "is", label: "is" },
          { value: "not", label: "is not" },
        ]}
        className="w-20"
      />
      <Select<Op> aria-label="Operator" value={op} onChange={(o) => onChange({ ...test, op: o })} items={ops.map((o) => ({ value: o, label: opLabel[o] }))} className="w-36" />
      {op !== "exists" &&
        (listOp(op) ? (
          <Input
            value={(test.values ?? []).join(", ")}
            placeholder={op === "cidr" ? "203.0.113.0/24, 2001:db8::/32" : "a, b, c"}
            onChange={(e) =>
              onChange({
                ...test,
                value: undefined,
                values: e.target.value
                  .split(",")
                  .map((v) => v.trim())
                  .filter(Boolean),
              })
            }
            className="min-w-40 flex-1"
            mono
            aria-label="Values"
          />
        ) : (
          <Input value={test.value ?? ""} placeholder={f === "path" ? "/admin" : ""} onChange={(e) => onChange({ ...test, value: e.target.value, values: undefined })} className="min-w-32 flex-1" mono aria-label="Value" />
        ))}
      <Button size="icon-sm" variant="ghost" aria-label="Remove condition" onClick={onRemove}>
        <X size={13} />
      </Button>
    </div>
  );
}

function num(v: string): number | undefined {
  const n = Number(v);
  return v.trim() === "" || !Number.isFinite(n) ? undefined : n;
}

function ActionFields({ a, set, services }: { a: Action; set(a: Partial<Action>): void; services: Resource[] }) {
  switch (a.type) {
    case "block":
    case "respond":
      return (
        <>
          <Input value={a.status ?? ""} inputMode="numeric" placeholder={a.type === "block" ? "403" : "200"} onChange={(e) => set({ status: num(e.target.value) })} className="w-24" aria-label="Status code" />
          <Textarea value={a.body ?? ""} placeholder="Body (optional)" onChange={(e) => set({ body: e.target.value })} mono aria-label="Body" />
          {a.type === "respond" && <HeaderList list={a.headers ?? []} onChange={(h) => set({ headers: h.map((x) => ({ ...x, where: "response", op: "set" })) })} fixed />}
        </>
      );
    case "redirect":
    case "rewrite":
      return (
        <>
          <div className="flex gap-1.5">
            {a.type === "redirect" && (
              <Select<string>
                aria-label="Status"
                value={String(a.status ?? 302)}
                onChange={(v) => set({ status: Number(v) })}
                items={[
                  { value: "301", label: "301 Moved permanently" },
                  { value: "302", label: "302 Found" },
                  { value: "303", label: "303 See other" },
                  { value: "307", label: "307 Temporary" },
                  { value: "308", label: "308 Permanent" },
                ]}
                className="w-52"
              />
            )}
            <Input
              value={(a.type === "redirect" ? a.location : a.path) ?? ""}
              placeholder={a.type === "redirect" ? "https://example.com{path} or /new/$1" : "/v2{path}"}
              onChange={(e) => set(a.type === "redirect" ? { location: e.target.value } : { path: e.target.value })}
              className="flex-1"
              mono
              aria-label={a.type === "redirect" ? "Location" : "New path"}
            />
          </div>
          <Input value={a.pattern ?? ""} placeholder="Path pattern for $1–$9, e.g. ^/blog/(.*)$ (optional)" onChange={(e) => set({ pattern: e.target.value || undefined })} mono aria-label="Pattern" />
          <p className="text-2xs text-fg-subtle">Placeholders: {"{path}"}, {"{query}"}, {"{uri}"}, {"{host}"}, and $1–$9 from the pattern.</p>
        </>
      );
    case "headers":
      return <HeaderList list={a.headers ?? []} onChange={(h) => set({ headers: h })} />;
    case "cache":
      return (
        <div className="flex items-center gap-1.5">
          <Segmented
            size="sm"
            aria-label="Caching"
            value={a.cache?.mode ?? "set"}
            onChange={(m) => set({ cache: { mode: m, ttl: m === "bypass" ? undefined : (a.cache?.ttl ?? 3600) } })}
            items={[
              { value: "set", label: "Cache", title: "Browsers and CDNs keep it" },
              { value: "cdn", label: "CDN only", title: "Shared caches keep it (s-maxage); browsers revalidate" },
              { value: "bypass", label: "Never", title: "Cache-Control: no-store" },
            ]}
          />
          {a.cache?.mode !== "bypass" && (
            <Input value={a.cache?.ttl ?? ""} inputMode="numeric" onChange={(e) => set({ cache: { mode: a.cache?.mode ?? "set", ttl: num(e.target.value) } })} className="w-28" aria-label="Seconds" placeholder="seconds" />
          )}
        </div>
      );
    case "rate_limit":
    case "challenge":
      return null; // GateFields.tsx
    case "route":
      return services.length ? (
        // Functions too (D126): the router hands the request to the function's handler, e.g. /api/* on a service's domain.
        <Select<string>
          aria-label="Service or function"
          value={a.service || null}
          onChange={(v) => set({ service: v })}
          items={services.map((s) => ({ value: s.id, label: s.name, description: s.kind === "function" ? "Function: its fetch handler" : s.internalHost }))}
          placeholder="Choose a service or function"
        />
      ) : (
        <p className="text-xs text-fg-muted">There is no other service or function in this environment yet.</p>
      );
  }
}

function HeaderList({ list, onChange, fixed }: { list: HeaderOp[]; onChange(h: HeaderOp[]): void; fixed?: boolean }) {
  const put = (i: number, h: Partial<HeaderOp>) => onChange(list.map((x, j) => (j === i ? { ...x, ...h } : x)));
  return (
    <div className="flex flex-col gap-1.5">
      {list.map((h, i) => (
        <div key={i} className="flex items-center gap-1.5">
          {!fixed && (
            <>
              <Select<"request" | "response">
                aria-label="Where"
                value={h.where ?? "response"}
                onChange={(v) => put(i, { where: v })}
                items={[
                  { value: "response", label: "Response" },
                  { value: "request", label: "Request" },
                ]}
                className="w-28"
              />
              <Select<"set" | "add" | "remove">
                aria-label="Change"
                value={h.op ?? "set"}
                onChange={(v) => put(i, { op: v, value: v === "remove" ? undefined : h.value })}
                items={[
                  { value: "set", label: "Set" },
                  { value: "add", label: "Add" },
                  { value: "remove", label: "Remove" },
                ]}
                className="w-24"
              />
            </>
          )}
          <Input value={h.name} placeholder="Header" onChange={(e) => put(i, { name: e.target.value })} className="w-44" mono aria-label="Header name" />
          {h.op !== "remove" && <Input value={h.value ?? ""} placeholder="Value" onChange={(e) => put(i, { value: e.target.value })} className="flex-1" mono aria-label="Header value" />}
          <Button size="icon-sm" variant="ghost" aria-label="Remove header" onClick={() => onChange(list.filter((_, j) => j !== i))}>
            <X size={13} />
          </Button>
        </div>
      ))}
      <Button size="xs" variant="ghost" icon={Plus} className="self-start" onClick={() => onChange([...list, { where: "response", op: "set", name: "", value: "" }])}>
        Header
      </Button>
    </div>
  );
}

