// ?mock=1: "How to fix" with its checks, pasted output and suggested fixes
// (D399). side-quest's Pumpkin crashes for want of AVX2 on an old Xeon: lscpu
// shows it, and the suggestions are to take another tag, to tell the program,
// or to give the virtual machine the real processor. staging's Worker ran out
// of memory. window.__kildMock.fixes(scene) shows what can go wrong.
import { ApiError } from "@/api/api";
import type { Deployment } from "@/api/types";
import { mockServer } from "@/mock/index";
import type { FixChecks, FixesApi, FixOutput, FixPlace, FixSuggestions, FixSuggestionView } from "./api";
import { builtin, type FixCommand } from "./logic";

export type FixScene = "" | "no_agent" | "unreachable" | "slow" | "went_away" | "missing" | "none" | "no_provider" | "no_answer";
let scene: FixScene = "";

const sleep = (ms: number, signal?: AbortSignal) =>
  new Promise<void>((done, fail) => {
    const t = setTimeout(done, ms);
    signal?.addEventListener("abort", () => (clearTimeout(t), fail(new DOMException("aborted", "AbortError"))));
  });
const same = (a: unknown, b: unknown) => JSON.stringify(a ?? null) === JSON.stringify(b ?? null);
const GB = 1024 ** 3;

const LSCPU = `Architecture:             x86_64
  CPU op-mode(s):         32-bit, 64-bit
  Address sizes:          46 bits physical, 48 bits virtual
  Byte Order:             Little Endian
CPU(s):                   16
  On-line CPU(s) list:    0-15
Vendor ID:                GenuineIntel
  Model name:             Intel(R) Xeon(R) CPU E5-2670 0 @ 2.60GHz
    CPU family:           6
    Model:                45
    Thread(s) per core:   2
    Core(s) per socket:   8
    Socket(s):            1
    Stepping:             7
    CPU max MHz:          3300.0000
    CPU min MHz:          1200.0000
    BogoMIPS:             5187.46
    Flags:                fpu vme de pse tsc msr pae mce cx8 apic sep mtrr pge mca cmov pat pse36 clflush dts acpi mmx fxsr sse sse2 ss ht tm pbe syscall nx pdpe1gb rdtscp lm constant_tsc arch_perfmon pebs bts rep_good nopl xtopology nonstop_tsc cpuid aperfmperf pni pclmulqdq dtes64 monitor ds_cpl vmx smx est tm2 ssse3 cx16 xtpr pdcm pcid dca sse4_1 sse4_2 x2apic popcnt tsc_deadline_timer aes xsave avx lahf_lm epb pti tpr_shadow flexpriority ept vpid xsaveopt dtherm ida arat pln pts
Virtualization features:
  Virtualization:         VT-x
Caches (sum of all):
  L1d:                    256 KiB (8 instances)
  L1i:                    256 KiB (8 instances)
  L2:                     2 MiB (8 instances)
  L3:                     20 MiB (1 instance)
NUMA:
  NUMA node(s):           1
  NUMA node0 CPU(s):      0-15`;

const FREE = `               total        used        free      shared  buff/cache   available
Mem:            31Gi        14Gi       1.2Gi       312Mi        16Gi        17Gi
Swap:             0B          0B          0B`;

/** What a check prints here, and the line that matters in it (core/fixes/lines.go). */
const PRINTS: Record<string, { output: string; line: string }> = {
  cpu: { output: LSCPU, line: "x86-64-v2, no AVX2 · Intel(R) Xeon(R) CPU E5-2670 0 @ 2.60GHz" },
  "cpu-virtualization": { output: "16", line: "The processor can virtualize (16 threads)" },
  "memory-top": { output: `${FREE}\n    PID COMMAND           RSS\n   2214 postgres       1843212\n   1187 kild            412880\n   3301 node            398112\n    921 containerd      121044`, line: "17Gi of 31Gi available, no swap" },
  "memory-kernel": { output: `${FREE}\n[88123.442101] Memory cgroup out of memory: Killed process 48211 (node) total-vm:2210344kB, anon-rss:523112kB`, line: "The kernel ended node to free memory · 17Gi of 31Gi available, no swap" },
  "disk-space": { output: "Filesystem      Size  Used Avail Use% Mounted on\n/dev/nvme0n1p2  480G  189G  291G  40% /\n/dev/nvme0n1p2  480G  189G  291G  40% /\nFilesystem       Inodes  IUsed    IFree IUse% Mounted on\n/dev/nvme0n1p2 31260672 812331 30448341    3% /", line: "40% of / is used, 291G free" },
};

/** What a check starts, a program on each line, as the API names it. */
const linesOf = (command: string) => command.split(/; |\n/).map((x) => x.replace(/^sudo /, ""));

const deploymentOf = (id: string) => mockServer()?.state.deployments.find((d) => d.id === id);

function outputOf(at: FixPlace, c: FixCommand, o: Partial<FixOutput>): FixOutput {
  const d = "deployment" in at ? deploymentOf(at.deployment) : undefined;
  return { check: c.check, line: "", output: "", at: new Date().toISOString(), ...(!o.pasted && { commands: linesOf(c.command), node: "server", nodeName: d?.node ?? "server-1" }), ...o };
}

const kept = new Map<string, FixSuggestions>();
const asking = new Set<string>();

function suggestionsFor(d: Deployment): Pick<FixSuggestions, "suggestions" | "none"> {
  if (scene !== "none" && d.resourceId === "res_pumpkin")
    return {
      suggestions: [
        { title: "Use the build for older processors", why: "This machine's Xeon E5-2670 stops at x86-64-v2 and has no AVX2. The tag 1.21 is built for x86-64-v3, and 1.21-generic is the same version without it.", change: { source: { image: "ghcr.io/example/pumpkin:1.21-generic" } } },
        { title: "Tell Pumpkin to leave AVX2 out", why: "Its log says that it picks the fast path when it starts, and PUMPKIN_SIMD=off keeps the slower code that runs on every processor.", change: { variables: { PUMPKIN_SIMD: "off" } } },
        {
          title: "Give the virtual machine the real processor",
          why: "If this server is a virtual machine on a newer computer, its CPU type hides AVX2 from everything in it.",
          steps: [
            { text: "See whether it has virtualization of its own", command: "grep -cE '^flags.*(vmx|svm)' /proc/cpuinfo", check: "cpu-virtualization" },
            { text: "On the Proxmox host, with this machine's number instead of 104. It takes effect after a full stop and start.", command: "qm set 104 --cpu host", manual: "the model wrote it" },
          ],
        },
      ],
    };
  if (scene !== "none" && d.resourceId === "res_worker")
    return {
      suggestions: [
        { title: "Run fewer jobs at once", why: "Each job holds about 60 MB, and 32 of them are more than its memory limit. Eight fit with room to spare.", change: { config: { memoryLimit: GB }, variables: { CONCURRENCY: "8" } } },
        {
          title: "See which program the kernel ended",
          why: "If it was a program beside the jobs and not the jobs themselves, a higher limit alone does not help for long.",
          steps: [{ text: "Its log names the program and how much memory it had", command: "free -h\nsudo dmesg | tail -n 30", check: "memory-kernel", root: true }],
        },
        { title: "Start it with a smaller heap", why: "Node takes as much memory as the machine has, not as the service may use. The log shows a heap of 900 MB just before the end.", change: { config: { startCommand: "node --max-old-space-size=384 dist/worker.js" } } },
      ],
    };
  return { suggestions: [], none: "The log ends without a reason, and nothing in the settings looks wrong. Deploy it once more: when it fails again, look at the last lines of the log and ask again with them." };
}

/** Holds a change against the draft as it is now, like core/api fixDoc.refresh. */
function refresh(was: FixSuggestionView, d: Deployment): FixSuggestionView {
  const v = { ...was, approve: "startCommand" in (was.change?.config ?? {}) || undefined };
  const st = mockServer()!.state;
  if (!v.change) return v;
  const r = st.resources[d.environmentId]?.find((x) => x.id === d.resourceId);
  const staged = (st.changesets[d.environmentId]?.changes ?? []).filter((c) => c.resourceId === d.resourceId);
  if (!r || staged.some((c) => c.op === "delete")) return { ...v, state: "outdated", problem: "The service was deleted, or its deletion is staged." };
  const want = [...(v.change.source ? [["source", v.change.source] as const] : []), ...Object.entries(v.change.config ?? {}).map(([k, x]) => [`config.${k}`, x] as const), ...Object.entries(v.change.variables ?? {}).map(([k, x]) => [`variables.${k}`, x] as const)];
  const live = (path: string) => (path === "source" ? r.source : path.startsWith("config.") ? r.config?.[path.slice(7)] : st.variables[r.id]?.find((x) => x.name === path.slice(10))?.value);
  const now = (path: string) => {
    const c = staged.find((x) => x.path === path);
    return c ? c.after : live(path);
  };
  const against = (from: (path: string) => unknown) =>
    want.filter(([path, x]) => !same(from(path), x)).map(([path, after]) => ({ id: `${r.id}:${path}`, resourceId: r.id, resourceName: r.name, op: "update" as const, path, before: from(path), after, summary: `Change ${path}`, impact: "deploy" as const }));
  const open = against(now);
  if (open.length) return { ...v, state: "ready", changes: open };
  const changed = against(live);
  return changed.length ? { ...v, state: "staged", changes: changed } : { ...v, state: "applied", changes: [] };
}

const view = (id: string): FixSuggestions => {
  const v = kept.get(id) ?? { suggestions: [], canAsk: true };
  const d = deploymentOf(id)!;
  return structuredClone({ ...v, asking: asking.has(id) || undefined, suggestions: v.suggestions.map((x) => refresh(x, d)) });
};

const WHY: Partial<Record<FixScene, { code: string; why: string }>> = {
  no_agent: { code: "no_agent", why: "This Kild runs without the kild agent, which runs the checks (deploy.agent is off, or this is not Linux). Run the command yourself and paste what it prints." },
  unreachable: { code: "node_unreachable", why: "server-1 has not answered for 4 minutes. Until it is back: run the command on it yourself and paste what it prints." },
};

export const mockFixes: Omit<FixesApi, "catalog"> = {
  async checks(at) {
    await sleep(60);
    const list = new Map<string, FixChecks["checks"][number]>();
    for (const s of builtin.flatMap(({ p }) => p.steps)) if (s.check && s.command) list.set(s.check, { id: s.check, title: s.check, root: s.root, port: !!s.port, commands: linesOf(s.command) });
    const name = ("deployment" in at && deploymentOf(at.deployment)?.node) || "server-1";
    return { machine: { node: "server", name, canRun: !WHY[scene], ...WHY[scene] }, checks: [...list.values()] };
  },
  async run(at, c, signal) {
    await sleep(scene === "slow" ? 8000 : 700, signal);
    if (scene === "went_away")
      throw new ApiError(502, "The machine went away", "The connection to server-1 ended while the check ran. A check changes nothing, so once the machine is back (Settings › Nodes) you can simply run it again. Or run the command there yourself and paste what it prints.", "node_went_away");
    if (scene === "missing") {
      const program = c.command.replace(/^sudo /, "").split(" ")[0];
      return outputOf(at, c, { output: `${program}: not installed`, line: `${program}: not installed`, exitCode: 127, missing: `${program} is not installed on this machine. Install it: sudo apt install util-linux` });
    }
    return outputOf(at, c, PRINTS[c.check!] ?? { output: "The demo has no output for this one.", line: "The demo has no output for this one." });
  },
  async read(at, c, text) {
    await sleep(120);
    const clean = text.trim();
    if (clean.length > 64 << 10) throw new ApiError(413, "Too much text", `It is ${clean.length >> 10} KB, and at most 64 KB can be pasted (fixes.paste.max_bytes). Paste the part that matters, such as the last lines.`, "too_large");
    const level = c.check === "cpu" && /flags:/i.test(clean) ? (/\bavx2\b/.test(clean) ? "x86-64-v3 · " : "x86-64-v2, no AVX2 · ") + (/model name:\s*(.+)/i.exec(clean)?.[1] ?? "") : "";
    return outputOf(at, c, { output: clean, line: level || (clean.split("\n").find((l) => l.trim()) ?? "").trim(), pasted: true });
  },
  async suggestions(id) {
    await sleep(60);
    return view(id);
  },
  async suggest(id) {
    asking.add(id);
    try {
      await sleep(scene === "no_provider" ? 200 : 2800);
      if (scene === "no_provider") throw new ApiError(422, "No model provider", "Suggesting fixes needs a model, and no provider is set up yet. Add one (OpenAI, OpenRouter, Anthropic or Gemini) in Settings → AI → Providers.", "no_provider");
      if (scene === "no_answer") throw new ApiError(422, "The model gave no usable answer", "Its three answers did not fit what Kild can stage. Ask again, or pick a stronger model for it (assistant.fixes.model in Settings → AI).", "fixes_not_written");
      kept.set(id, { ...suggestionsFor(deploymentOf(id)!), canAsk: true, askedAt: new Date().toISOString(), model: "fake-1", usage: { inputTokens: 3214, outputTokens: 412 } });
    } finally {
      asking.delete(id);
    }
    return view(id);
  },
};

// oxlint-disable-next-line no-underscore-dangle -- the documented dev hook name
if (typeof window !== "undefined" && window.__kildMock) window.__kildMock.fixes = (s = "") => void (scene = s);
