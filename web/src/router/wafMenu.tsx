// The firewall's actions on a matched request (D217), shared by the HTTP log's
// line menu and the WAF card: "Add exclusion…" (asks where, then stages the
// exclusion in your draft), "Copy rule id" and "Open rule docs". The scope
// picker follows Cloudflare's WAF exceptions (skip a rule for a matching
// request) and the Core Rule Set's tuning guide (remove a rule by id on a
// path, never everywhere by default).
import { ClipboardCopy, ExternalLink, ShieldOff } from "lucide-react";
import { useState } from "react";
import { queryClient } from "@/app/queryClient";
import { copy, errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { toast } from "@/ui/toast";
import { pathLabel, scopePath, type WafScope } from "./waf";
import { ruleDocs, wafApi, wafViewKey } from "./wafApi";

function ScopePicker({ path, onChange }: { path: string; onChange(s: WafScope): void }) {
  const [scope, setScope] = useState<WafScope>("path");
  const folder = scopePath(path, "prefix");
  const pick = (s: WafScope) => {
    setScope(s);
    onChange(s);
  };
  return (
    <div className="flex flex-col gap-2">
      <Segmented
        size="sm"
        aria-label="Where"
        value={scope}
        onChange={pick}
        items={[
          { value: "path", label: "This path" },
          ...(folder ? [{ value: "prefix" as const, label: "This folder" }] : []),
          { value: "all", label: "Every path" },
        ]}
      />
      <p className="min-h-4 text-xs text-fg-muted">
        Skipped on <span className="font-mono text-fg">{pathLabel(scopePath(path, scope))}</span>
        {scope === "all" && ": the rule stops protecting the whole service."}
      </p>
    </div>
  );
}

/** Asks where, then stages an exclusion for the rules. Resolves true when staged. */
export async function addWafExclusion(resourceId: string, ids: number[], path: string): Promise<boolean> {
  let scope: WafScope = "path";
  const list = ids.join(", ");
  const ok = await confirm({
    title: `Skip rule ${list}?`,
    body: (
      <div className="flex flex-col gap-3">
        <p>The firewall stops checking {ids.length === 1 ? "this rule" : "these rules"} where you pick. Use it for a false alarm; a real attack it caught then goes through.</p>
        <ScopePicker path={path} onChange={(s) => (scope = s)} />
      </div>
    ),
    confirmLabel: "Add exclusion",
  });
  if (!ok) return false;
  const where = scopePath(path, scope);
  try {
    await wafApi.addExclusion(resourceId, { rules: ids, path: where });
  } catch (e) {
    toast({ tone: "danger", title: "Couldn't add the exclusion", description: errorText(e) });
    return false;
  }
  void queryClient.invalidateQueries({ queryKey: ["env"] });
  void queryClient.invalidateQueries({ queryKey: wafViewKey(resourceId) });
  toast({ tone: "success", title: "Exclusion staged", description: `Rule ${list} on ${pathLabel(where)}. Apply the changes to use it.` });
  return true;
}

/** Menu rows for a firewall match. */
export function wafEntries(resourceId: string, ids: number[], path: string): MenuEntry[] {
  const docs: MenuEntry[] = ids.map((id) => ({ kind: "item", label: ids.length > 1 ? String(id) : "Open rule docs", icon: ExternalLink, onSelect: () => void window.open(ruleDocs(id), "_blank", "noopener") }));
  return [
    { kind: "item", label: "Add exclusion…", icon: ShieldOff, onSelect: () => void addWafExclusion(resourceId, ids, path) },
    { kind: "item", label: ids.length > 1 ? "Copy rule ids" : "Copy rule id", icon: ClipboardCopy, onSelect: () => void copy(ids.join(","), ids.length > 1 ? "rule ids" : "rule id") },
    ids.length > 1 ? { kind: "submenu", label: "Open rule docs", icon: ExternalLink, items: docs } : docs[0]!,
  ];
}
