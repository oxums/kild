// Dev-only gallery of every design-system component (mounted at /dev/ui).
import {
  Activity,
  ArrowUpRight,
  Box,
  Copy,
  Cpu,
  Database,
  Gauge,
  KeyRound,
  LayoutGrid,
  MoreHorizontal,
  Pencil,
  Plus,
  RefreshCw,
  Rocket,
  RotateCcw,
  Settings,
  Terminal,
  Trash2,
  Upload,
} from "lucide-react";
import { useState, type ReactNode } from "react";
import type { DeploymentState } from "@/api/types";
import { Button, IconButton } from "./button";
import { confirm, HoldButton } from "./confirm";
import { useContextMenu } from "./context-menu";
import { Dialog, Sheet } from "./dialog";
import { DropdownMenu } from "./dropdown";
import { EmptyState } from "./empty-state";
import { Field, Input, SearchInput, Textarea } from "./input";
import { Kbd } from "./kbd";
import type { MenuEntry } from "./menu-types";
import { Segmented } from "./segmented";
import { Select } from "./select";
import { Skeleton } from "./skeleton";
import { Slider } from "./slider";
import { Spinner, type SpinnerKind } from "./spinners";
import { StatusDot, StatusLine } from "./status";
import { Switch } from "./switch";
import { IconTabs, Tabs } from "./tabs";
import { toast } from "./toast";
import { Tip } from "./tooltip";

const hourAgo = Date.now() - 3600_000;
const wait = (ms: number, fail = false) => new Promise((res, rej) => setTimeout(fail ? rej : res, ms));

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="rounded-lg border border-line bg-surface p-5">
      <h2 className="mb-4 font-display text-[15px] text-fg">{title}</h2>
      <div className="flex flex-wrap items-center gap-3">{children}</div>
    </section>
  );
}

const states: DeploymentState[] = ["active", "sleeping", "paused", "queued", "waiting", "building", "deploying", "failed", "crashed", "draining", "removed", "skipped", "cancelled"];

export function UIGallery() {
  const [seg, setSeg] = useState<"canvas" | "metrics" | "sandboxes" | "settings">("canvas");
  const [seg2, setSeg2] = useState<"table" | "raw">("table");
  const [tab, setTab] = useState<"deployments" | "variables" | "metrics" | "shell" | "settings">("deployments");
  const [tab2, setTab2] = useState<"build" | "runtime" | "diff">("build");
  const [sel, setSel] = useState<"server-1" | "server-2" | "auto">("auto");
  const [on, setOn] = useState(true);
  const [num, setNum] = useState(1.2);
  const [q, setQ] = useState("");
  const [name, setName] = useState("");
  const [dialog, setDialog] = useState(false);
  const [sheet, setSheet] = useState(false);
  const [checked, setChecked] = useState(true);

  const menu = (): MenuEntry[] => [
    { kind: "item", label: "Open", icon: ArrowUpRight, shortcut: ["enter"], onSelect: () => toast({ title: "Open" }) },
    { kind: "item", label: "Rename", icon: Pencil, shortcut: ["f2"], onSelect: () => toast({ title: "Rename" }) },
    {
      kind: "submenu",
      label: "Copy",
      icon: Copy,
      items: [
        { kind: "item", label: "URL", onSelect: () => toast({ title: "Copied URL", tone: "success" }) },
        { kind: "item", label: "Internal hostname", onSelect: () => toast({ title: "Copied hostname", tone: "success" }) },
        { kind: "item", label: "ID", shortcut: ["mod", "shift", "c"], onSelect: () => toast({ title: "Copied ID", tone: "success" }) },
        {
          kind: "submenu",
          label: "As…",
          items: [
            { kind: "item", label: "JSON", onSelect: () => {} },
            { kind: "item", label: "Environment variable", onSelect: () => {} },
          ],
        },
      ],
    },
    { kind: "separator" },
    { kind: "label", label: "Deploy" },
    { kind: "item", label: "Redeploy", icon: Rocket, shortcut: ["shift", "r"], onSelect: () => void toast.promise(wait(1500), { loading: "Redeploying api…", success: "Deployed api", error: "Deploy failed" }) },
    { kind: "item", label: "Restart", icon: RefreshCw, onSelect: () => {} },
    { kind: "item", label: "Rollback", icon: RotateCcw, disabled: "No previous deployment to roll back to", onSelect: () => {} },
    { kind: "item", label: "Shell", icon: Terminal, disabled: "Arrives in P2", onSelect: () => {} },
    { kind: "item", label: "Sleep when idle", checked, onSelect: () => setChecked((c) => !c) },
    { kind: "separator" },
    {
      kind: "item",
      label: "Delete",
      icon: Trash2,
      danger: true,
      shortcut: ["mod", "backspace"],
      onSelect: async () => {
        if (await confirm({ title: "Delete api?", body: "The service, its deployments and its variables are removed.", danger: true, typeToConfirm: "api" }))
          toast({ title: "Deleted api", undo: () => wait(600) });
      },
    },
  ];
  const onCtx = useContextMenu(menu);

  return (
    <div className="h-full overflow-y-auto bg-bg">
      <div className="mx-auto flex max-w-5xl flex-col gap-4 p-8">
        <header className="mb-2">
          <h1 className="font-display text-2xl text-fg">Design system</h1>
          <p className="text-fg-muted">Every component in web/src/ui. Right-click anything.</p>
        </header>

        <Section title="Buttons">
          <Button variant="primary" icon={Plus}>
            Add
          </Button>
          <Button>Secondary</Button>
          <Button variant="outline">Outline</Button>
          <Button variant="ghost">Ghost</Button>
          <Button variant="danger" icon={Trash2}>
            Delete
          </Button>
          <Button variant="primary" onClick={() => wait(1200)}>
            Async (1.2s)
          </Button>
          <Button onClick={() => wait(150)}>Fast (no spinner)</Button>
          <Button pending>Pending</Button>
          <Button disabled>Disabled</Button>
          <Button size="xs">xs</Button>
          <Button size="sm">sm</Button>
          <Button size="lg" iconRight={ArrowUpRight}>
            lg
          </Button>
          <IconButton label="Settings" icon={Settings} shortcut={["mod", ","]} />
          <IconButton label="Upload" icon={Upload} size="icon-sm" onClick={() => wait(1000)} />
          <HoldButton onConfirm={() => toast({ title: "Held!", tone: "success" })}>Hold to delete</HoldButton>
        </Section>

        <Section title="Spinners (loading.dev)">
          {(["classic", "fill", "scan", "atom", "trace", "stencil", "beacon", "lenticular", "vault", "knot", "lockstep", "umbra"] as SpinnerKind[]).map((k) => (
            <div key={k} className="flex w-28 flex-col items-center gap-2 rounded-md bg-surface-2 py-4 text-fg">
              <div className="flex items-end gap-3">
                <Spinner kind={k} size={12} />
                <Spinner kind={k} size={20} />
                <Spinner kind={k} size={32} className="text-building" />
              </div>
              <span className="font-mono text-2xs text-fg-muted">{k}</span>
            </div>
          ))}
        </Section>

        <Section title="Status">
          <div className="grid grid-cols-4 gap-x-8 gap-y-2">
            {states.map((s) => (
              <StatusLine key={s} state={s} />
            ))}
            <StatusLine state="building" label="(15s) Building…" />
            <StatusLine state="active" since={hourAgo} />
            <span className="inline-flex items-center gap-2 text-xs text-fg-muted">
              <StatusDot state="crashed" /> dot only
            </span>
          </div>
        </Section>

        <Section title="Segmented and tabs">
          <Segmented
            value={seg}
            onChange={setSeg}
            showLabel="active"
            items={[
              { value: "canvas", label: "Canvas", icon: LayoutGrid },
              { value: "metrics", label: "Metrics", icon: Activity },
              { value: "sandboxes", label: "Sandboxes", icon: Box },
              { value: "settings", label: "Settings", icon: Settings },
            ]}
          />
          <Segmented size="sm" value={seg2} onChange={setSeg2} items={[{ value: "table", label: "Table" }, { value: "raw", label: "Raw" }]} />
          <IconTabs
            value={tab}
            onChange={setTab}
            items={[
              { value: "deployments", label: "Deployments", icon: Rocket },
              { value: "variables", label: "Variables", icon: KeyRound },
              { value: "metrics", label: "Metrics", icon: Gauge },
              { value: "shell", label: "Shell", icon: Terminal, disabled: "Arrives in P2" },
              { value: "settings", label: "Settings", icon: Settings },
            ]}
          />
          <Tabs value={tab2} onChange={setTab2} items={[{ value: "build", label: "Build logs" }, { value: "runtime", label: "Runtime logs" }, { value: "diff", label: "Diff", disabled: "Arrives in P1" }]} />
        </Section>

        <Section title="Form controls">
          <div className="grid w-full grid-cols-3 gap-4">
            <Field label="Service name" hint="Lowercase, digits and dashes" error={name && !/^[a-z0-9-]+$/.test(name) ? "Only lowercase letters, digits and dashes" : undefined}>
              <Input value={name} onChange={(e) => setName(e.target.value)} placeholder="api" />
            </Field>
            <Field label="Search">
              <SearchInput value={q} onChange={setQ} placeholder="Filter services" shortcut={["/"]} />
            </Field>
            <Field label="Server">
              <Select
                value={sel}
                onChange={setSel}
                items={[
                  { value: "auto", label: "Automatic", icon: <Cpu size={13} /> },
                  { value: "server-1", label: "server-1", hint: "10.0.0.1" },
                  { value: "server-2", label: "server-2", hint: "10.0.0.2" },
                ]}
              />
            </Field>
            <Field label="Notes">
              <Textarea placeholder="Right-click me for Cut / Copy / Paste" />
            </Field>
            <Field label="Zoom step">
              <Slider value={num} onChange={setNum} min={1} max={2} step={0.05} unit="×" />
            </Field>
            <Field label="Snap to grid">
              <div className="flex h-8 items-center gap-3">
                <Switch checked={on} onCheckedChange={setOn} />
                <Switch checked={false} onCheckedChange={() => {}} disabled />
              </div>
            </Field>
          </div>
        </Section>

        <Section title="Menus">
          <div
            onContextMenu={onCtx}
            className="grid h-36 w-80 place-items-center rounded-md border border-dashed border-line-strong text-fg-subtle"
          >
            Right-click here
          </div>
          <DropdownMenu trigger={<Button icon={MoreHorizontal}>Dropdown</Button>} entries={menu()} />
          <DropdownMenu trigger={<IconButton label="More" icon={MoreHorizontal} />} entries={menu()} align="end" />
          <span className="text-xs text-fg-muted">
            Kbd: <Kbd keys={["mod", "k"]} /> <Kbd keys={["shift", "mod", "p"]} /> <Kbd keys={["?"]} />
          </span>
          <Tip content="Tooltip with a shortcut" shortcut={["mod", "s"]}>
            <Button variant="ghost">Hover me</Button>
          </Tip>
          <Tip content="Neighbours open instantly">
            <Button variant="ghost">And me</Button>
          </Tip>
        </Section>

        <Section title="Toasts">
          <Button onClick={() => void toast({ title: "Saved" })}>Neutral</Button>
          <Button onClick={() => void toast({ title: "Deployed api", description: "Built in 45s · server-1", tone: "success" })}>Success</Button>
          <Button onClick={() => void toast({ title: "Build crashed", description: "exit code 1 in step npm run build", tone: "danger", action: { label: "Logs", onClick: () => {} } })}>Danger + action</Button>
          <Button onClick={() => void toast({ title: "Heads up", tone: "info" })}>Info</Button>
          <Button onClick={() => void toast({ title: "Deleted variable DATABASE_URL", undo: () => wait(800) })}>Undo</Button>
          <Button onClick={() => void toast.promise(wait(1500), { loading: "Applying 3 changes…", success: "Applied 3 changes", error: "Failed" })}>Promise ok</Button>
          <Button onClick={() => void toast.promise(wait(1500, true), { loading: "Connecting…", success: "Connected", error: "Couldn't connect" }).catch(() => {})}>Promise fail</Button>
        </Section>

        <Section title="Dialogs and confirmation">
          <Button onClick={() => setDialog(true)}>Dialog</Button>
          <Button onClick={() => setSheet(true)}>Sheet</Button>
          <Button onClick={async () => toast({ title: String(await confirm({ title: "Discard 3 staged changes?", body: "They have not been applied." })) })}>Confirm</Button>
          <Button variant="danger" onClick={async () => toast({ title: String(await confirm({ title: "Delete volume data?", danger: true, typeToConfirm: "data", body: "228mb of files are deleted forever." })) })}>
            Typed confirm
          </Button>
          <Button variant="danger" onClick={async () => toast({ title: String(await confirm({ title: "Stop all services?", danger: true, hold: true, confirmLabel: "Stop all" })) })}>
            Hold confirm
          </Button>
        </Section>

        <Section title="Skeleton and empty state">
          <div className="flex w-64 flex-col gap-2">
            <Skeleton className="h-5 w-40" />
            <Skeleton className="h-4 w-56" />
            <Skeleton className="h-4 w-32" />
          </div>
          <EmptyState icon={Database} title="No variables yet" body="Variables are injected into every deployment of this service." action={<Button size="sm" icon={Plus}>Add variable</Button>} />
        </Section>
      </div>

      <Dialog open={dialog} onOpenChange={setDialog} title="Rename service" description="The internal hostname changes too." footer={<><Button variant="ghost" onClick={() => setDialog(false)}>Cancel</Button><Button variant="primary" onClick={() => wait(800).then(() => setDialog(false))}>Save</Button></>}>
        <Input defaultValue="api" />
      </Dialog>
      <Sheet open={sheet} onOpenChange={setSheet} title="Review changes" description="3 staged changes" footer={<Button variant="primary">Apply</Button>}>
        <div className="flex flex-col gap-2">
          {Array.from({ length: 12 }, (_, i) => (
            <Skeleton key={i} className="h-8 w-full" />
          ))}
        </div>
      </Sheet>
    </div>
  );
}
