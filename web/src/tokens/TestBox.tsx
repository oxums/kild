// Test a trust rule against a real token: paste a JWT or claims JSON, see
// each condition pass or fail with springy marks. Decoding happens locally
// (nothing leaves the page until Test); the server then runs the same check
// the exchange does (POST /v1/projects/{id}/token-trusts/test), optionally
// verifying the signature against the issuer's keys.
import { FlaskConical, Sparkles } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Textarea } from "@/ui/input";
import { Switch } from "@/ui/switch";
import { tokensApi } from "./api";
import { conditionLabel, parsePaste } from "./logic";
import { PassMark, ProblemCard, problemOf, type Problem } from "./parts";
import type { TrustInput, TrustTestResult } from "./types";

export function TestBox({ projectId, target, sample, disabled }: { projectId: string; target: () => { trustId: string } | { rule: TrustInput }; sample?: () => Record<string, unknown>; disabled?: string }) {
  const [text, setText] = useState("");
  const [verify, setVerify] = useState(false);
  const [result, setResult] = useState<TrustTestResult | null>(null);
  const [problem, setProblem] = useState<Problem | null>(null);
  const [run, setRun] = useState(0);
  const stagger = useSetting("ui.tokens.list_stagger");
  const spring = useSpring("snappy");
  const id = useId();
  const paste = parsePaste(text);

  const test = async () => {
    if (paste.kind === "empty" || paste.kind === "bad") return;
    setProblem(null);
    try {
      const r = await tokensApi.testTrust(projectId, { ...target(), ...(paste.kind === "jwt" ? { token: paste.token, verify } : { claims: paste.claims }) });
      setResult(r);
      setRun((n) => n + 1);
    } catch (err) {
      setResult(null);
      setProblem(problemOf(err));
    }
  };

  const detected =
    paste.kind === "jwt" ? `JWT · sub ${String(paste.claims.sub ?? "missing")}` : paste.kind === "claims" ? `Claims JSON · ${Object.keys(paste.claims).length} claims` : paste.kind === "bad" ? paste.error : "Paste a token from a workflow run, or its claims as JSON.";

  return (
    <div className="flex flex-col gap-2">
      <label htmlFor={id} className="sr-only">
        Token or claims
      </label>
      <Textarea
        id={id}
        mono
        rows={4}
        value={text}
        onChange={(e) => {
          setText(e.target.value);
          setResult(null);
        }}
        spellCheck={false}
        placeholder={'eyJhbGciOi…  or  {"sub": "repo:acme/shop:ref:refs/heads/main", …}'}
        aria-invalid={paste.kind === "bad" || undefined}
        className="max-h-40 min-h-20 text-[11px]"
      />
      <div className="flex min-h-7 items-center gap-2 text-2xs">
        <span className={cn("min-w-0 flex-1 truncate", paste.kind === "bad" ? "text-danger" : "text-fg-subtle")} title={detected} role={paste.kind === "bad" ? "alert" : undefined}>
          {detected}
        </span>
        {sample && (
          <Button size="xs" variant="ghost" icon={Sparkles} onClick={() => setText(JSON.stringify(sample(), null, 2))}>
            Sample claims
          </Button>
        )}
        <span className={cn("flex items-center gap-1.5 text-fg-muted transition-opacity", paste.kind !== "jwt" && "opacity-40")}>
          <Switch checked={verify && paste.kind === "jwt"} disabled={paste.kind !== "jwt"} onCheckedChange={setVerify} aria-label="Verify the signature" />
          Verify signature
        </span>
        <Button size="sm" icon={FlaskConical} onClick={test} disabled={!!disabled || paste.kind === "empty" || paste.kind === "bad"} title={disabled}>
          Test
        </Button>
      </div>
      {problem && <ProblemCard problem={problem} />}
      <AnimatePresence initial={false} mode="popLayout">
        {result && (
          <motion.div key={run} initial={{ opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: -4 }} transition={spring} className="overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]">
            <div className={cn("flex items-center gap-2 px-3 py-2 text-xs font-medium", result.match ? "bg-live/10 text-live" : "bg-crashed/10 text-crashed")}>
              <PassMark pass={result.match} />
              {result.match ? "This token would get a Kild token." : "This token would be refused."}
              <span className="ml-auto truncate font-mono text-[10px] font-normal text-fg-subtle" title={result.subject}>
                {result.subject}
              </span>
            </div>
            <ul className="divide-y divide-line">
              {result.checks.map((c, i) => (
                <li key={c.condition} className="flex items-start gap-2.5 px-3 py-1.5 text-xs">
                  <span className="mt-px">
                    <PassMark pass={c.pass} delay={(i * stagger) / 1000 + 0.05} />
                  </span>
                  <span className="w-24 shrink-0 truncate text-fg">{conditionLabel(c.condition)}</span>
                  <span className="min-w-0 flex-1">
                    <span className="block truncate font-mono text-[11px] text-fg-muted" title={c.actual}>
                      {c.actual || <span className="text-fg-faint">missing</span>}
                    </span>
                    {!c.pass && (
                      <span className="block truncate text-2xs text-fg-subtle" title={c.expected}>
                        expected <span className="font-mono">{c.expected}</span>
                        {c.detail ? ` · ${c.detail}` : ""}
                      </span>
                    )}
                  </span>
                </li>
              ))}
            </ul>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
