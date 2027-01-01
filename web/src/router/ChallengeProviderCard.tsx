// Settings › Challenge (D198): the Cap instance that checks visitors on
// routes with a challenge rule, bound at the scope the settings screen edits
// (instance, workspace or project; the nearest one applies). URL, site key
// and secret (write only), Test (Cap answers and accepts the key), Save,
// Unlink (asks first) and, for a project, Rotate clearance keys (asks
// first). The card's context menu has the same actions.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Copy, FlaskConical, KeyRound, Link2Off, Save, ShieldCheck } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { parseScope } from "@/settings/links";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import { Hold } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { gateApi, providerKey, type ChallengeProvider, type ProviderScope, type ProviderView } from "./gateApi";

export function toProviderScope(scope?: string): ProviderScope {
  const r = parseScope(scope);
  if (r?.id && (r.scope === "project" || r.scope === "workspace")) return { kind: r.scope, id: r.id };
  return { kind: "instance" };
}

export function ChallengeProviderCard({ scope }: { scope?: string }) {
  const sc = toProviderScope(scope);
  const qc = useQueryClient();
  const key = providerKey(sc);
  const q = useQuery({ queryKey: key, queryFn: () => gateApi.provider(sc) });
  const v = q.data;
  const [form, setForm] = useState<ChallengeProvider>({ url: "", siteKey: "", secret: "" });
  const [seen, setSeen] = useState<ProviderView | undefined>(undefined);
  if (v && v !== seen) {
    setSeen(v);
    setForm({ url: v.bound?.url ?? "", siteKey: v.bound?.siteKey ?? "", secret: "" });
  }
  const [test, setTest] = useState<{ ok: boolean; message: string } | null>(null);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const where = sc.kind === "instance" ? "this instance" : `this ${sc.kind}`;
  const at = sc.kind === "project" ? { project: sc.id } : sc.kind === "workspace" ? { workspace: sc.id } : undefined;
  const dirty = !!v && (form.url !== (v.bound?.url ?? "") || form.siteKey !== (v.bound?.siteKey ?? "") || !!form.secret);
  const can = v?.canManage ?? false;

  const put = (next: ProviderView) => qc.setQueryData(key, next);
  const save = async () => {
    try {
      put(await gateApi.setProvider(sc, form));
      toast({ title: "Challenge provider saved", description: "Routers use it for new challenges at once.", tone: "success" });
    } catch (e) {
      toast({ title: "Couldn't save the provider", description: errorText(e), tone: "danger" });
    }
  };
  const runTest = async () => {
    try {
      setTest(await gateApi.testProvider({ ...form, url: form.url || v?.effective?.url || "", siteKey: form.siteKey || v?.effective?.siteKey || "" }, at));
    } catch (e) {
      setTest({ ok: false, message: errorText(e) });
    }
  };
  const unlink = async () => {
    if (!(await confirm({ title: "Unlink the challenge provider?", body: `Challenged routes in ${where} then use the next scope's provider, or follow challenge.on_unreachable without one.`, confirmLabel: "Unlink", danger: true }))) return;
    try {
      put(await gateApi.unlinkProvider(sc));
    } catch (e) {
      toast({ title: "Couldn't unlink", description: errorText(e), tone: "danger" });
    }
  };
  const rotate = async () => {
    if (sc.kind !== "project") return;
    if (!(await confirm({ title: "Rotate clearance keys?", body: "Visitors who passed keep going until their pass expires, except passes signed with the key before the current one: those end now.", confirmLabel: "Rotate", danger: true }))) return;
    try {
      const r = await gateApi.rotateKeys(sc.id);
      toast({ title: "New clearance key", description: `Key ${r.keyId}; routers pick it up with the next route update.`, tone: "success" });
    } catch (e) {
      toast({ title: "Couldn't rotate the keys", description: errorText(e), tone: "danger" });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Test", icon: FlaskConical, disabled: !(form.url || v?.effective) && "Type Cap's URL first", onSelect: () => void runTest() },
    { kind: "item", label: "Save", icon: Save, disabled: !can ? "You can't change it here" : !dirty && "Nothing changed", onSelect: () => void save() },
    { kind: "item", label: "Copy URL", icon: Copy, disabled: !v?.effective && "Nothing linked", onSelect: () => void copy(v!.effective!.url, "URL") },
    ...(sc.kind === "project" ? [{ kind: "item", label: "Rotate clearance keys…", icon: KeyRound, disabled: !can && "You can't change it here", onSelect: () => void rotate() } as const] : []),
    { kind: "separator" },
    { kind: "item", label: "Unlink…", icon: Link2Off, danger: true, disabled: !can ? "You can't change it here" : !v?.bound && "Nothing linked here", onSelect: () => void unlink() },
  ]);

  const inherited = v?.effective && !v.bound ? v.effective : null;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- every menu action is also a button
    <div onContextMenu={menu} className="flex flex-col gap-2.5 px-4 py-3">
      <p className="flex min-h-5 items-center gap-1.5 text-xs text-fg-muted">
        <ShieldCheck size={13} className={cn(v?.effective ? (v.unreachable ? "text-paused" : "text-live") : "text-fg-faint")} aria-hidden />
        {!v && q.isError ? (
          <span role="alert" className="text-danger">
            Couldn't load the challenge provider: {errorText(q.error)}{" "}
            <button type="button" onClick={() => void q.refetch()} className="cursor-pointer font-medium underline underline-offset-2">
              Try again
            </button>
          </span>
        ) : !v
          ? "Loading…"
          : inherited
            ? `Inherited from the ${inherited.scope.kind}: ${inherited.url}. Set one here to override it.`
            : v.bound
              ? `Linked here${v.unreachable ? "; Cap is not answering, so visitors follow challenge.on_unreachable" : ""}.`
              : `No Cap is linked for ${where}. Deploy the Cap template, make a site key in its dashboard, then link it here.`}
      </p>
      {q.isPending && <Hold />}
      <div className="grid gap-2 sm:grid-cols-[1.4fr_1fr_1fr]">
        <Input value={form.url} disabled={!can} onChange={(e) => setForm({ ...form, url: e.target.value })} placeholder="http://cap:3000" mono aria-label="Cap URL" />
        <Input value={form.siteKey} disabled={!can} onChange={(e) => setForm({ ...form, siteKey: e.target.value })} placeholder="Site key" mono aria-label="Site key" />
        <Input
          value={form.secret ?? ""}
          type="password"
          autoComplete="off"
          disabled={!can}
          onChange={(e) => setForm({ ...form, secret: e.target.value })}
          placeholder={v?.bound?.hasSecret ? "Secret (kept)" : "Secret"}
          mono
          aria-label="Secret"
        />
      </div>
      <div className="flex items-center gap-2">
        <Button size="sm" icon={FlaskConical} onClick={runTest} disabled={!(form.url || v?.effective)}>
          Test
        </Button>
        <Button size="sm" variant="primary" icon={Save} onClick={save} disabled={!can || !dirty || !form.url || !form.siteKey}>
          Save
        </Button>
        <span className="flex-1" />
        {sc.kind === "project" && (
          <Button size="sm" variant="ghost" icon={KeyRound} onClick={rotate} disabled={!can}>
            Rotate keys…
          </Button>
        )}
        {v?.bound && (
          <Button size="sm" variant="ghost" icon={Link2Off} onClick={unlink} disabled={!can}>
            Unlink…
          </Button>
        )}
      </div>
      {/* The result line keeps its height: a test never moves the card. */}
      <div className="relative h-8 overflow-hidden text-xs" aria-live="polite">
        <AnimatePresence initial={false} mode="popLayout">
          {test && (
            <motion.p
              key={test.message}
              initial={{ opacity: 0, y: reduce ? 0 : 6 }}
              animate={{ opacity: 1, y: 0 }}
              exit={{ opacity: 0, y: reduce ? 0 : -6 }}
              transition={spring}
              className={cn("absolute inset-0 line-clamp-2", test.ok ? "text-live" : "text-crashed")}
              title={test.message}
            >
              {test.message}
            </motion.p>
          )}
        </AnimatePresence>
      </div>
    </div>
  );
}
