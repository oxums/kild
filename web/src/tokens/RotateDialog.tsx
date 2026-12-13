// Rotate a token: pick how long the old secret keeps working (a grace window
// so CI can switch without downtime, as AWS key rotation and Stripe's
// "roll key" do), see what will happen, then the new secret once and the old
// token's new end time.
import { useQuery } from "@tanstack/react-query";
import { ArrowRight, Clock } from "lucide-react";
import { useState } from "react";
import { projectsQuery } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Segmented } from "@/ui/segmented";
import { tokensApi } from "./api";
import { bindingLabel, countdown, fullDate, graceChoices, humanDuration, parsePresets } from "./logic";
import { ProblemCard, problemOf, TypeChip, useNow, type Problem } from "./parts";
import { putTokens, useTokenOptions } from "./queries";
import { SecretFooter, SecretPanel, useSecretGuard } from "./SecretPanel";
import type { RotatedToken, Token } from "./types";

export function RotateDialog({ token, open, onClose }: { token: Token; open: boolean; onClose(): void }) {
  const limits = useTokenOptions().data?.limits;
  const dir = useQuery(projectsQuery).data;
  const presets = useSetting("ui.tokens.grace_presets");
  const choices = graceChoices(parsePresets(presets), limits);
  const def = (limits?.graceSeconds ?? 3600) * 1000;
  const [grace, setGrace] = useState<number | null>(null);
  const ms = grace ?? def;
  const [problem, setProblem] = useState<Problem | null>(null);
  const [result, setResult] = useState<RotatedToken | null>(null);
  const guard = useSecretGuard();
  const now = useNow();
  const left = Date.parse(token.expiresAt) - now;

  const rotate = async () => {
    setProblem(null);
    try {
      const r = await tokensApi.rotate(token.id, Math.round(ms / 1000));
      putTokens(queryClient, r.previous, r.token);
      setResult(r);
    } catch (err) {
      setProblem(problemOf(err));
    }
  };

  const close = () => {
    if (guard.guardClose(!!result)) onClose();
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      title={result ? `Rotated “${token.name}”` : `Rotate “${token.name}”?`}
      description={
        <span className="flex items-center gap-2">
          <TypeChip type={token.type} /> <span className="font-mono text-xs">{token.hint}</span> · {bindingLabel(token, dir)}
        </span>
      }
      footer={
        result ? (
          <SecretFooter copied={guard.copied} asking={guard.asking} nudge={guard.nudge} onAsk={guard.setAsking} onDone={onClose} />
        ) : (
          <>
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button variant="primary" onClick={rotate}>
              Rotate token
            </Button>
          </>
        )
      }
    >
      {result ? (
        <SecretPanel
          secret={result.secret}
          onCopied={guard.markCopied}
          extra={
            <div className="flex items-center gap-2 rounded-md bg-surface-2 px-3 py-2 text-xs text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
              <Clock size={13} className="shrink-0" aria-hidden />
              {result.previous.revokedAt ? (
                <span>The old secret ({result.previous.hint}) is revoked.</span>
              ) : (
                <span>
                  The old secret ({result.previous.hint}) keeps working until <b className="font-medium text-fg">{fullDate(result.previous.expiresAt)}</b> ({countdown(result.previous.expiresAt)}). Update CI before then.
                </span>
              )}
            </div>
          }
        />
      ) : (
        <div className="flex flex-col gap-3">
          <p className="text-pretty text-fg-muted">
            Kild issues a new secret with the same name, type, binding and scopes, valid for the same length of time from now ({humanDuration(Math.max(0, Math.round(left / 60_000) * 60_000)) || "—"} left on this one).
          </p>
          <div className="flex flex-col gap-1.5">
            <span className="text-xs font-medium text-fg-muted">Old secret keeps working for</span>
            <Segmented<string> value={String(ms)} onChange={(v) => setGrace(Number(v))} aria-label="Grace period" className="self-start" items={choices.map((c) => ({ value: String(c.ms), label: c.ms === def && c.ms ? `${c.label} · default` : c.label, disabled: c.disabled }))} />
          </div>
          <div className="flex items-start gap-2.5 rounded-md bg-surface-2 p-3 text-xs shadow-[0_0_0_1px_var(--color-line)]">
            <span className="grid min-h-9 items-center text-pretty text-fg-muted">
              {ms === 0 ? (
                <span>
                  <b className="font-medium text-crashed">The old secret stops working now.</b> Anything still using it fails until you give it the new one.
                </span>
              ) : (
                <span className="inline-flex flex-wrap items-center gap-1">
                  New secret works now <ArrowRight size={12} aria-hidden /> old one keeps working for <b className="font-medium text-fg">{humanDuration(ms)}</b> (until {fullDate(new Date(now + Math.min(ms, Math.max(0, left))).toISOString())}), then stops.
                </span>
              )}
            </span>
          </div>
          {problem && <ProblemCard problem={problem} />}
        </div>
      )}
    </Dialog>
  );
}
