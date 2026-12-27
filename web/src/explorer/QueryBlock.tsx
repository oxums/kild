// A telemetry query the assistant wrote (a ```kql block, or ```railql from before the language had its name): highlighted, with
// Open in explorer and Add to dashboard, so a suggestion is one click from use.
import { useNavigate } from "@tanstack/react-router";
import { ArrowUpRight, LayoutDashboard } from "lucide-react";
import { useState } from "react";
import { useAppContext } from "@/app/context";
import { CopyButton } from "@/panel/CopyButton";
import { IconButton } from "@/ui/button";
import { AddToDashboard } from "./AddToDashboard";
import { tokenClass, tokenize } from "./lang";

export function QueryBlock({ code }: { code: string }) {
  const { projectId, envId } = useAppContext();
  const navigate = useNavigate();
  const [adding, setAdding] = useState(false);
  const q = code.trim();
  return (
    <div className="group/code relative">
      <pre className="overflow-x-auto rounded-md bg-canvas py-2 pr-24 pl-2.5 font-mono text-[12px] leading-[1.5] text-fg">
        {tokenize(code).map((t, i) => (
          <span key={i} className={tokenClass[t.kind]}>
            {code.slice(t.start, t.end)}
          </span>
        ))}
      </pre>
      <div className="absolute top-1 right-1 flex items-center gap-0.5 opacity-0 transition-opacity group-hover/code:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100">
        {projectId && envId && (
          <>
            <IconButton label="Open in explorer" size="icon-sm" icon={ArrowUpRight} onClick={() => void navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId, envId }, search: { q } })} />
            <IconButton label="Add to dashboard" size="icon-sm" icon={LayoutDashboard} onClick={() => setAdding(true)} />
          </>
        )}
        <CopyButton text={code} what="query" />
      </div>
      {projectId && <AddToDashboard open={adding} onClose={() => setAdding(false)} projectId={projectId} query={q} title="Query" />}
    </div>
  );
}
