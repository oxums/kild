// A look inside the restored copy before anything live changes (Neon's time
// travel assist): the explorer's own table browser on the copy, and a
// read-only query. The copy stops by itself after pitr.preview.ttl.
import { Play, Power, Table2, TerminalSquare } from "lucide-react";
import { useState } from "react";
import { Explorer } from "@/data/Explorer";
import { Grid } from "@/data/Grid";
import { Problem } from "@/data/parts";
import { setSection, usePrefill, useSection } from "@/data/store";
import type { Result } from "@/data/types";
import { localZone } from "@/gates/time";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import { Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { useNow } from "../parts";
import type { Restore } from "../types";
import { pitrApi } from "./api";
import { startPreview } from "./ops";
import { shortStamp, stamp } from "./time";

export function Preview({ restore: r }: { restore: Restore }) {
  const tz = localZone();
  const now = useNow(1000);
  const until = r.previewUntil ? Date.parse(r.previewUntil) : 0;
  const running = until > now;
  const section = useSection(r.id) === "query" ? "query" : "browse"; // "Query in console" in the browser switches it
  return (
    <div className="flex flex-col gap-2">
      <div className="flex h-8 items-center gap-3">
        <Segmented
          size="sm"
          aria-label="Look at the copy"
          value={section}
          onChange={(v) => setSection(r.id, v)}
          items={[
            { value: "browse", label: "Tables", icon: Table2 },
            { value: "query", label: "Query", icon: TerminalSquare },
          ]}
        />
        <span className="min-w-0 flex-1 truncate text-xs text-fg-subtle tabular">
          {r.targetTime && `${r.targetResourceName} as it was at ${stamp(Date.parse(r.targetTime), tz)}. `}
          {running && `The copy runs until ${shortStamp(until, tz, now).replace(/:\d\d(?= |$)/, "")}.`}
        </span>
      </div>
      <div className="h-[340px]">
        {!running ? (
          <div className="grid h-full place-items-center rounded-md bg-surface-2">
            <EmptyState
              icon={Power}
              title="The copy is stopped"
              body="It runs for a while after a restore so you can look at it. Its data is still there: start it again, or swap it in or discard it as it is."
              action={
                <Button size="sm" icon={Play} onClick={() => startPreview(r)}>
                  Start again
                </Button>
              }
            />
          </div>
        ) : section === "query" ? (
          <CopyQuery id={r.id} />
        ) : (
          <Explorer resourceId={r.id} engine="postgres" />
        )}
      </div>
    </div>
  );
}

function CopyQuery({ id }: { id: string }) {
  const rows = useSetting("ui.data.console_rows");
  const [text, setText] = useState(usePrefill(id)?.query ?? "");
  const [out, setOut] = useState<Result | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const run = async () => {
    if (busy || !text.trim()) return;
    setBusy(true);
    try {
      setOut(await pitrApi.query(id, text));
      setError(null);
    } catch (err) {
      setError(err);
    }
    setBusy(false);
  };
  return (
    <div className="flex h-full flex-col gap-2">
      <div className="flex items-end gap-2">
        <Textarea
          mono
          rows={rows}
          aria-label="Query on the restored copy"
          placeholder="SELECT * FROM orders LIMIT 50. Read-only; Ctrl+Enter runs it."
          spellCheck={false}
          value={text}
          onChange={(e) => setText(e.target.value)}
          onKeyDown={(e) => {
            if (e.key !== "Enter" || !(e.metaKey || e.ctrlKey)) return;
            e.preventDefault();
            void run();
          }}
          className="max-h-32"
        />
        <Button size="sm" variant="primary" icon={Play} disabled={!text.trim()} onClick={run}>
          Run
        </Button>
      </div>
      {error ? <Problem error={error} /> : out ? <Grid label="Result" columns={out.columns} rows={out.rows} className="min-h-0 flex-1" empty={<p className="px-3 py-6 font-sans text-xs text-fg-subtle">No rows.</p>} /> : <p className="py-6 text-center text-xs text-fg-subtle">Check a row you expect to be back, before you swap the copy in.</p>}
    </div>
  );
}
