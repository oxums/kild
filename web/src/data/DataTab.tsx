// The Data tab of a database resource (docs/08-data-and-storage.md "Explorer",
// "Pooling, extensions"): Browse (objects + rows), Query (the console),
// Pooling, Extensions and Availability (Postgres). The server connects to the
// database on the private network; the browser never does.
import { Blocks, Crown, Database, Play, Rocket, RotateCcw, Table2, TerminalSquare, Waves } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { runAction } from "@/actions/registry";
import { useStagedIds } from "@/api/queries";
import type { Resource } from "@/api/types";
import { DatabasePitrChip } from "@/backups/pitr/PitrChip";
import { bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { serviceStatus, StatusLine } from "@/ui/status";
import { Tabs } from "@/ui/tabs";
import { Console } from "./Console";
import { Explorer } from "./Explorer";
import { Extensions } from "./Extensions";
import { Availability } from "./ha/Availability";
import { isPart } from "./ha/parts";
import { guessEngine } from "./logic";
import { Problem } from "./parts";
import { Pooling } from "./Pooling";
import { useDatabase } from "./queries";
import { setSection, useSection, type Section } from "./store";

/** The Data tab's icon in the service panel. */
export const DataIcon = Database;

const engineName: Record<string, string> = { postgres: "PostgreSQL", mysql: "MySQL", redis: "Redis", mongo: "MongoDB", couchdb: "CouchDB", qdrant: "Qdrant" };

// Wire-compatible forks share an engine; the image says which one it is.
function displayName(engine: string, image = "") {
  const forks: [string, string][] = [["dragonfly", "Dragonfly"], ["valkey", "Valkey"], ["mariadb", "MariaDB"]];
  return forks.find(([k]) => image.includes(k))?.[1] ?? engineName[engine] ?? "Unknown";
}

export function DataTab({ envId, resource: r }: { envId: string; resource: Resource }) {
  const rev = `${r.status?.deploymentId ?? ""}:${r.status?.state ?? ""}`;
  const view = useDatabase(r.id, rev);
  const want = useSection(r.id);
  const reduce = useReduce();
  const fade = useSpring("snappy");
  const v = view.data;
  // The image says it before the server does: Availability has to open while the database is down.
  const pg = (v?.engine ?? guessEngine(r)) === "postgres";
  // Another member of a group has the same data; what is set up for all of them is on the database.
  const own = pg && !isPart(r);
  const section: Section = (!own && (want === "pooling" || want === "extensions")) || (!pg && want === "availability") ? "browse" : want;
  const needsRun = section !== "pooling" && section !== "availability";

  const items = [
    { value: "browse" as const, label: "Browse", icon: Table2 },
    { value: "query" as const, label: "Query", icon: TerminalSquare },
    ...(own
      ? [
          { value: "pooling" as const, label: "Pooling", icon: Waves },
          { value: "extensions" as const, label: "Extensions", icon: Blocks },
        ]
      : []),
    ...(pg ? [{ value: "availability" as const, label: "Availability", icon: Crown }] : []),
  ];

  return (
    <div className="@container flex h-full min-h-[420px] flex-col gap-3">
      {/* Five sections fill the narrow panel: what runs goes on a line of its own there, and the tabs drop their icons before anything is cut off. */}
      <div className="flex shrink-0 flex-col gap-1.5 @2xl:h-8 @2xl:flex-row @2xl:items-center @2xl:gap-3">
        <Tabs<Section> aria-label="Data sections" value={section} onChange={(s) => setSection(r.id, s)} items={items} className="min-w-0 overflow-x-auto overflow-y-hidden [scrollbar-width:none] @2xl:flex-1 @max-md:[&_svg]:hidden" />
        <div className="flex h-5 min-w-0 items-center justify-between gap-3">
          {v && own && <DatabasePitrChip subject={{ envId, resourceId: r.id, name: r.name, kind: r.kind, engine: "postgres" }} />}
          <span className="ml-auto min-w-0 truncate font-mono text-2xs text-fg-subtle tabular-nums" title={v?.sizeMeasuredAt ? `${v.image ?? ""} · size measured ${new Date(v.sizeMeasuredAt).toLocaleString()}` : v?.image}>
            {v ? `${displayName(v.engine, v.image)}${v.version ? ` ${v.version}` : ""}${v.sizeBytes ? ` · ${bytes(v.sizeBytes, 1)}` : ""}` : <Skeleton fixed className="h-3 w-20" />}
          </span>
        </div>
      </div>
      <div className="relative min-h-0 flex-1">
        <AnimatePresence initial={false} mode="popLayout">
          <motion.div
            key={section + (v && needsRun && !v.running ? ":off" : "")}
            initial={{ opacity: 0, y: reduce ? 0 : 4, filter: "blur(2px)" }}
            animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
            exit={{ opacity: 0, filter: "blur(2px)", transition: { duration: 0.1 } }}
            transition={fade}
            className="h-full"
          >
            {section === "availability" ? (
              <Availability envId={envId} resource={r} />
            ) : view.isError && !v ? (
              <Problem error={view.error} onRetry={() => view.refetch()} />
            ) : !v ? (
              <Skeleton className="h-full w-full rounded-md" />
            ) : !v.explorer ? (
              <EmptyState
                icon={Database}
                title="Kild can't open this one"
                body={`${r.name} runs ${v.image || "an image"} that isn't an engine the explorer knows (PostgreSQL, MySQL/MariaDB, Redis/Valkey/Dragonfly, MongoDB, CouchDB, Qdrant). Open its own client inside it with \`kild shell ${r.name}\` or the Shell tab${v.image?.includes("scylla") ? ', then run `cqlsh -u "$SCYLLA_USER" -p "$SCYLLA_PASSWORD"`' : ""}.`}
              />
            ) : needsRun && !v.running ? (
              <NotRunning envId={envId} r={r} />
            ) : section === "browse" ? (
              <Explorer resourceId={r.id} engine={v.engine} />
            ) : section === "query" ? (
              <Console resourceId={r.id} engine={v.engine} dbName={r.name} />
            ) : section === "pooling" && v.pooling ? (
              <Pooling envId={envId} resourceId={r.id} dbName={r.name} pooling={v.pooling} />
            ) : (
              <Extensions envId={envId} resourceId={r.id} dbName={r.name} />
            )}
          </motion.div>
        </AnimatePresence>
      </div>
    </div>
  );
}

/** Why there's nothing to explore yet, and the one action that fixes it. */
function NotRunning({ envId, r }: { envId: string; r: Resource }) {
  const staged = useStagedIds(envId).has(r.id);
  const s = serviceStatus(r.status, "Not deployed");
  const starting = s.tone === "building" || s.tone === "restarting" || s.tone === "queued";
  const failed = r.status?.state === "crashed" || r.status?.state === "failed";
  return (
    <div className="flex h-full flex-col items-center justify-center">
      <EmptyState
        icon={starting ? undefined : Database}
        title={starting ? `${r.name} is starting` : failed ? `${r.name} isn't running` : !r.status ? `${r.name} isn't deployed yet` : `${r.name} isn't running`}
        body={
          starting
            ? "The explorer opens here by itself as soon as it serves."
            : failed
              ? `Its last deployment ${r.status?.state === "crashed" ? "crashed" : "failed"}${r.status?.message ? `: ${r.status.message}` : ""}. Check its logs in Deployments, fix it, then redeploy.`
              : staged
                ? "It has staged changes. Deploy them to start it; the explorer connects to the running database."
                : "The explorer connects to the running database, and there is none. Start it with a redeploy."
        }
        action={
          starting ? (
            <StatusLine state={s.state} label={s.label} tone={s.tone} className="text-xs" />
          ) : staged ? (
            <Button variant="primary" size="sm" icon={Rocket} onClick={() => runAction("canvas.deploy", { envId }) as Promise<unknown>}>
              Deploy
            </Button>
          ) : (
            <div className="flex gap-2">
              {failed && (
                <Button size="sm" variant="ghost" icon={Play} onClick={() => runAction("service.deployments", { targets: [r.id] }) as Promise<unknown>}>
                  Deployments
                </Button>
              )}
              <Button variant="primary" size="sm" icon={RotateCcw} onClick={() => runAction("service.redeploy", { targets: [r.id], envId }) as Promise<unknown>}>
                Redeploy
              </Button>
            </div>
          )
        }
      />
    </div>
  );
}

