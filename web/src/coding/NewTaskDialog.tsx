// New coding task: what to do, on which repository, and whether it runs
// unattended (headless: it opens a pull request by itself) or as a
// workspace you talk to. It answers at once; the task boots in the list.
import { Code2 } from "lucide-react";
import { useState } from "react";
import { why } from "@/automations/logic";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Kbd } from "@/ui/kbd";
import { Switch } from "@/ui/switch";
import { codingApi, type CodingTask, type CodingTaskView } from "./api";
import { draftOf } from "./drafts";
import { repoOf, terminal, tooLong } from "./logic";
import { putTask } from "./queries";
import { unanswered } from "./turns";

const LAST_REPO = "kild.coding.repository";

/** All that was asked of a task and not answered, also what somebody was typing when it ended: its field is gone. */
const words = (v: CodingTaskView) => [...unanswered(v), terminal(v.task.state) ? draftOf(v.task.id).trim() : ""].filter(Boolean).join("\n\n");

/** from: a task to start again. The dialog begins with its words. */
export function NewTaskDialog({ envId, from, open, onOpenChange, onCreated }: { envId: string; from?: CodingTaskView; open: boolean; onOpenChange(o: boolean): void; onCreated(t: CodingTask): void }) {
  const [prompt, setPrompt] = useState(() => (from ? words(from) : ""));
  const [repo, setRepo] = useState(() => from?.task.repository ?? localStorage.getItem(LAST_REPO) ?? "");
  const [base, setBase] = useState(from?.task.baseBranch ?? "");
  const [headless, setHeadless] = useState(from?.task.headless ?? true);
  const [error, setError] = useState<string | null>(null);
  const [pending, setPending] = useState(false);

  const submit = async () => {
    setError(null);
    if (!prompt.trim()) return setError("Say what to do, as you would tell a colleague.");
    const long = tooLong(prompt.trim(), "task");
    if (long) return setError(long);
    const repository = repoOf(repo);
    if (!repository.includes("/")) return setError("Give the repository as owner/name, for example acme/web (a URL works too).");
    setPending(true);
    try {
      const t = await codingApi.create(envId, { prompt: prompt.trim(), repository, source: repository === from?.task.repository ? from.task.source : undefined, baseBranch: base.trim() || undefined, headless });
      localStorage.setItem(LAST_REPO, repository);
      putTask(t);
      onCreated(t);
      onOpenChange(false);
      setPrompt("");
    } catch (e) {
      setError(why(e));
    } finally {
      setPending(false);
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title="New coding task"
      description="An agent works on a checkout in a sandbox. It never holds your forge's write credentials: Kild opens the pull request for it."
      footer={
        <>
          <Button size="sm" variant="ghost" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" icon={Code2} pending={pending} onClick={submit}>
            Start
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <Field
          label="What to do"
          htmlFor="coding-prompt"
          hint={
            <>
              <Kbd keys={["mod", "enter"]} /> starts it.
            </>
          }
        >
          <Textarea
            id="coding-prompt"
            autoFocus
            rows={4}
            value={prompt}
            onChange={(e) => setPrompt(e.target.value)}
            onKeyDown={(e) => {
              if (e.key !== "Enter" || !(e.metaKey || e.ctrlKey)) return;
              e.preventDefault();
              void submit();
            }}
            placeholder="Add a /healthz endpoint that answers ok, and a test for it."
          />
        </Field>
        <div className="grid grid-cols-[1fr_10rem] gap-3">
          <Field label="Repository" htmlFor="coding-repo" hint="owner/name or a URL.">
            <Input id="coding-repo" value={repo} onChange={(e) => setRepo(e.target.value)} placeholder="acme/web" spellCheck={false} />
          </Field>
          <Field label="Base branch" htmlFor="coding-base" hint="Empty: the default.">
            <Input id="coding-base" value={base} onChange={(e) => setBase(e.target.value)} placeholder="main" spellCheck={false} />
          </Field>
        </div>
        <div className="flex items-start justify-between gap-4 rounded-md bg-surface-2 px-3 py-2.5">
          <span className="flex flex-col gap-0.5">
            <span className="text-[13px] font-medium text-fg">Run unattended</span>
            <span className="text-2xs text-fg-subtle">
              {headless ? "It works alone and opens a pull request; its preview environment deploys from it." : "A workspace: it waits for your messages and opens the pull request when you ask."}
            </span>
          </span>
          <Switch checked={headless} onCheckedChange={setHeadless} aria-label="Run unattended" />
        </div>
        {/* One line kept for the error: showing it never moves the form. */}
        <div role="alert" className="min-h-4 text-2xs leading-4 text-pretty text-danger">
          {error}
        </div>
        <button type="submit" hidden aria-label="Start" />
      </form>
    </Dialog>
  );
}
