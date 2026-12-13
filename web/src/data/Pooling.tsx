// PgBouncer for a Postgres database: one switch stages a "<db>-pooler"
// service and points DATABASE_URL at it, while DATABASE_UNPOOLED_URL stays
// direct. What transaction pooling breaks is from pgbouncer.org/features.html.
import { useQueryClient } from "@tanstack/react-query";
import { ExternalLink, Waves } from "lucide-react";
import { AnimatePresence } from "motion/react";
import { useState } from "react";
import { qk, useResource, useStagedIds } from "@/api/queries";
import { confirm } from "@/ui/confirm";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Switch } from "@/ui/switch";
import { db } from "./api";
import { Problem, StagedNote } from "./parts";
import { dk } from "./queries";
import type { PoolingView, PoolMode, SetPoolingInput } from "./types";

const breaks: Record<PoolMode, string> = {
  transaction: "Each transaction may run on a different server connection, so session state doesn't survive: LISTEN/NOTIFY, session advisory locks, SET/RESET, PREPARE, WITH HOLD cursors and temporary tables that outlive a transaction. Use DATABASE_UNPOOLED_URL for those (migrations, job queues).",
  session: "Each client keeps one server connection until it disconnects: everything works, but it only saves connection setup, not connections.",
  statement: "Like transaction pooling, and multi-statement transactions are refused too. Only for autocommit workloads.",
};

export function Pooling({ envId, resourceId, dbName, pooling }: { envId: string; resourceId: string; dbName: string; pooling: PoolingView }) {
  const qc = useQueryClient();
  const r = useResource(envId, resourceId);
  const staged = useStagedIds(envId);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [clients, setClients] = useState(String(pooling.maxClientConn));
  const [pool, setPool] = useState(String(pooling.defaultPoolSize));
  const [offMode, setOffMode] = useState(pooling.mode); // the mode to start with while pooling is off
  const mode = pooling.enabled ? pooling.mode : offMode;
  // Server values changed (another tab, a deploy): show them.
  const [base, setBase] = useState(pooling);
  if (base !== pooling) {
    setBase(pooling);
    setClients(String(pooling.maxClientConn));
    setPool(String(pooling.defaultPoolSize));
  }
  const isStaged = staged.has(resourceId) || (!!pooling.resourceId && staged.has(pooling.resourceId));
  const poolerName = pooling.name || `${dbName}-pooler`;

  const send = async (input: SetPoolingInput) => {
    setBusy(true);
    try {
      const out = await db.setPooling(resourceId, input);
      setError(null);
      qc.setQueriesData({ queryKey: dk.all(resourceId) }, (v: unknown) => (v && typeof v === "object" && "engine" in v ? { ...v, pooling: out.pooling } : v));
      void qc.invalidateQueries({ queryKey: dk.all(resourceId) });
      void qc.invalidateQueries({ queryKey: qk.env(envId) });
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };

  const toggle = async (on: boolean) => {
    if (!on) {
      const ok = await confirm({
        title: `Turn off pooling for ${dbName}?`,
        body: `This stages removing the ${poolerName} service and points DATABASE_URL back at ${dbName} directly. Connected services reconnect directly on their next deploy; an app with more connections than Postgres's max_connections will start failing.`,
        confirmLabel: "Stage removal",
        danger: true,
      });
      if (!ok) return;
      return send({ enabled: false });
    }
    const n = (s: string) => (Number.isFinite(Number(s)) && Number(s) > 0 ? Math.round(Number(s)) : undefined);
    return send({ enabled: true, mode, maxClientConn: n(clients), defaultPoolSize: n(pool), position: r ? { x: r.position.x + 320, y: r.position.y } : undefined });
  };

  const tune = (patch: Partial<SetPoolingInput>) => pooling.enabled && void send({ enabled: true, ...patch });
  const commitNumber = (key: "maxClientConn" | "defaultPoolSize", raw: string, cur: number) => {
    const v = Math.round(Number(raw));
    if (!Number.isFinite(v) || v < 1 || v === cur) return;
    tune({ [key]: v });
  };

  return (
    <div className="flex flex-col gap-4">
      <section className="flex items-start gap-3 rounded-md bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="grid size-8 shrink-0 place-items-center rounded-sm bg-surface-3 text-fg-muted">
          <Waves size={16} strokeWidth={1.8} />
        </div>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2">
            <span className="font-display text-[15px] text-fg">Connection pooling</span>
            <span className="font-mono text-2xs text-fg-subtle">PgBouncer</span>
          </div>
          <p className="mt-1 text-xs text-pretty text-fg-muted">
            Many app connections share a few Postgres connections, so serverless functions and replicas don't run out of <span className="font-mono">max_connections</span>. Kild adds a <span className="font-mono text-fg">{poolerName}</span> service next to {dbName}.
          </p>
        </div>
        <Switch aria-label="Connection pooling" checked={pooling.enabled} disabled={busy} onCheckedChange={(on) => void toggle(on)} />
      </section>

      <div className="grid grid-cols-2 gap-2">
        <UrlCard name="DATABASE_URL" body={pooling.enabled ? `Through ${poolerName} (pooled). What connected services use by default.` : `Straight to ${dbName}. Pooled once you turn pooling on.`} accent={pooling.enabled} />
        <UrlCard name="DATABASE_UNPOOLED_URL" body={`Always straight to ${dbName}: for migrations, LISTEN/NOTIFY, advisory locks and long sessions.`} />
      </div>

      <div className="flex flex-col gap-2">
        <div className="flex h-7 items-center justify-between gap-2">
          <span className="text-xs font-medium text-fg-muted">Pool mode</span>
          <Segmented<PoolMode>
            size="sm"
            aria-label="Pool mode"
            value={mode}
            onChange={(m) => (pooling.enabled ? tune({ mode: m }) : setOffMode(m))}
            items={[
              { value: "transaction", label: "Transaction" },
              { value: "session", label: "Session" },
              { value: "statement", label: "Statement" },
            ]}
          />
        </div>
        <p className="min-h-12 text-xs text-pretty text-fg-subtle">
          {breaks[mode]}{" "}
          <a href="https://www.pgbouncer.org/features.html" target="_blank" rel="noreferrer" className="inline-flex items-center gap-0.5 text-fg-muted underline-offset-2 hover:text-fg hover:underline">
            What each mode supports <ExternalLink size={11} />
          </a>
        </p>
      </div>

      <div className="grid grid-cols-2 gap-3">
        <Field label="Max client connections" hint="Clients PgBouncer accepts">
          <Input mono inputMode="numeric" aria-label="Max client connections" value={clients} onChange={(e) => setClients(e.target.value.replace(/\D/g, ""))} onBlur={() => commitNumber("maxClientConn", clients, pooling.maxClientConn)} onKeyDown={(e) => e.key === "Enter" && commitNumber("maxClientConn", clients, pooling.maxClientConn)} />
        </Field>
        <Field label="Pool size" hint="Postgres connections per database and user">
          <Input mono inputMode="numeric" aria-label="Pool size" value={pool} onChange={(e) => setPool(e.target.value.replace(/\D/g, ""))} onBlur={() => commitNumber("defaultPoolSize", pool, pooling.defaultPoolSize)} onKeyDown={(e) => e.key === "Enter" && commitNumber("defaultPoolSize", pool, pooling.defaultPoolSize)} />
        </Field>
      </div>

      {/* Reserved: the staged note and errors appear here without moving what's above. */}
      <div className="min-h-[52px]">
        <AnimatePresence mode="popLayout" initial={false}>
          {error ? (
            <Problem key="err" error={error} onRetry={() => setError(null)} />
          ) : isStaged ? (
            <StagedNote key="staged" envId={envId}>
              Staged. It takes effect when you deploy; connected services pick up the new URL on their next deploy.
            </StagedNote>
          ) : null}
        </AnimatePresence>
      </div>
    </div>
  );
}

function UrlCard({ name, body, accent }: { name: string; body: string; accent?: boolean }) {
  return (
    <div className="rounded-md bg-surface p-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className={accent ? "font-mono text-[11px] text-live" : "font-mono text-[11px] text-fg"}>{name}</div>
      <p className="mt-1 text-2xs text-pretty text-fg-subtle">{body}</p>
    </div>
  );
}
