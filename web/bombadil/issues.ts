// What a run found, as issues on GitHub: one for each fault, however often it is seen (.github/workflows/bombadil.yml, every night).
//   bun web/bombadil/issues.ts <folder with findings.json>     --dry-run only says what it would do
// It needs gh, signed in. A fault is known again by its name, which stands in the issue. Seen again, the issue says so
// without writing to anybody; closed, it is opened again, unless somebody closed it as not planned. One that was not
// seen for a while is closed.
import { spawnSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";

const LABEL = process.env.KILD_BOMBADIL_ISSUE_LABEL || "bombadil";
/** So that one broken build does not fill the list. The rest comes the next night. */
const MOST_NEW = Number(process.env.KILD_BOMBADIL_ISSUES_MAX || 20);
/** It goes another way every night, so once without a fault says little. */
const CLOSE_AFTER_DAYS = Number(process.env.KILD_BOMBADIL_ISSUES_CLOSE_DAYS || 14);

interface Fault {
  name: string;
  property: string;
  sentence: string;
  start: string;
  seed: number;
  steps: string[];
  short: boolean;
  gone: boolean;
}
interface Issue {
  number: number;
  body: string;
  state: "OPEN" | "CLOSED";
  stateReason: string;
}

const dry = process.argv.includes("--dry-run");
const folder = process.argv.slice(2).find((a) => !a.startsWith("--"));
if (!folder) {
  console.error("bombadil: which folder? Give the one with findings.json: bun web/bombadil/issues.ts .cache/bombadil/once");
  process.exit(1);
}
const run = process.env.GITHUB_RUN_ID;
const page = run && `${process.env.GITHUB_SERVER_URL}/${process.env.GITHUB_REPOSITORY}/actions/runs/${run}`;
const today = new Date().toISOString().slice(0, 10);

function gh(args: string[], input?: string): string {
  const r = spawnSync("gh", args, { encoding: "utf8", input, maxBuffer: 64 << 20 });
  if (r.status !== 0) throw new Error(`gh ${args.slice(0, 2).join(" ")} failed: ${r.error?.message ?? r.stderr.trim()}`);
  return r.stdout;
}
const change = (what: string, args: string[], input?: string) => {
  console.log(what);
  if (!dry) gh(args, input);
};

/** Text of the page in a block of its own: in one, nothing is a link, a mention or the end of the block. */
const block = (text: string) => `\`\`\`\`text\n${text.replaceAll("````", "'''' ")}\n\`\`\`\``;
const marker = (name: string) => `<!-- bombadil:${name} -->`;
const nameIn = (body: string) => /<!-- bombadil:(\S+) -->/.exec(body)?.[1];
const field = (body: string, of: string) => new RegExp(`<!-- ${of}:(\\S+) -->`).exec(body)?.[1];

function text(f: Fault, first: string, nights: number): string {
  const steps = f.steps.map((s, i) => `${i + 1}. ${s}`);
  return [
    `Bombadil used the web app by itself, with demo data, and this must never happen:`,
    block(`${f.property}: ${f.sentence}`),
    `**Steps**, from \`${f.start}\` with seed ${f.seed}${f.short ? "" : " (they may not be the fewest)"}:`,
    block(steps.slice(-40).join("\n") || "none: it is there when the page opens"),
    ...(steps.length > 40 ? [`${steps.length - 40} steps before these are in the run's files.`] : []),
    ...(run ? [`**Do them again:**`, block(`gh run download ${run} -n bombadil -D .cache/bombadil/once\nbun web/bombadil/run.ts again ${f.name}`)] : []),
    `First seen ${first}, last seen ${today}, in ${nights} ${nights === 1 ? "run" : "runs"}.${page ? ` [The last run](${page})` : ""}`,
    `If the property asks for something wrong, correct it in \`web/bombadil\`. See "Bombadil" in docs/14-dev-release.md.`,
    `${marker(f.name)}<!-- first:${first} --><!-- last:${today} --><!-- runs:${nights} -->`,
  ].join("\n\n");
}
const title = (f: Fault) => `Web: ${f.sentence.replace(/\s+/g, " ").slice(0, 120)} (${f.property})`;

const faults = (JSON.parse(readFileSync(join(folder, "findings.json"), "utf8")) as Fault[]).filter((f) => !f.gone);
if (!dry) gh(["label", "create", LABEL, "--force", "--color", "f97316", "--description", "Found by Bombadil, which uses the web app by itself"]);
const issues = JSON.parse(gh(["issue", "list", "--label", LABEL, "--state", "all", "--limit", "1000", "--json", "number,body,state,stateReason"])) as Issue[];

let made = 0;
for (const f of faults) {
  const all = issues.filter((i) => nameIn(i.body) === f.name);
  const old = all.find((i) => i.state === "OPEN") ?? all[0]; // the newest comes first
  if (!old) {
    if (made++ < MOST_NEW) change(`new: ${f.name}`, ["issue", "create", "--label", LABEL, "--title", title(f), "--body-file", "-"], text(f, today, 1));
    continue;
  }
  if (old.state === "CLOSED" && old.stateReason === "NOT_PLANNED") {
    console.log(`left closed as not planned: #${old.number} ${f.name}`);
    continue;
  }
  change(`seen again: #${old.number} ${f.name}`, ["issue", "edit", String(old.number), "--body-file", "-"], text(f, field(old.body, "first") ?? today, Number(field(old.body, "runs") ?? 1) + 1));
  if (old.state === "CLOSED") change(`  and opened again`, ["issue", "reopen", String(old.number), "--comment", `It is there again.${page ? ` [The run](${page})` : ""}`]);
}
if (made > MOST_NEW) console.log(`${made - MOST_NEW} more are left for the next run (at most ${MOST_NEW} new ones at once)`);

for (const i of issues) {
  const last = field(i.body, "last");
  if (i.state !== "OPEN" || !last || faults.some((f) => f.name === nameIn(i.body))) continue;
  const days = Math.floor((Date.parse(today) - Date.parse(last)) / 86_400_000);
  if (days >= CLOSE_AFTER_DAYS) change(`closed: #${i.number}, not seen for ${days} days`, ["issue", "close", String(i.number), "--comment", `Not seen for ${days} days, so it is probably fixed. It is opened again when it comes back.`]);
}
console.log(`${faults.length} faults, ${Math.min(made, MOST_NEW)} new issues`);
