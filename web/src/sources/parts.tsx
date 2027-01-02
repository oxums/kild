// Small pieces shared by Settings → GitHub, the setup wizard and the repo picker.
import { Link } from "@tanstack/react-router";
import { Info } from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { connectGitHub, disconnectGitHub } from "./actions";
import { openCreateApp } from "./AppUrls";
import type { GitHubAccount } from "./types";

/** GitHub's mark (Lucide dropped brand icons). Sized like a Lucide icon. */
export function GitHubMark({ size = 16, className }: { size?: number; className?: string }) {
  return (
    <svg width={size} height={size} viewBox="0 0 16 16" fill="currentColor" aria-hidden className={cn("shrink-0", className)}>
      <path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.013 8.013 0 0016 8c0-4.42-3.58-8-8-8z" />
    </svg>
  );
}

/** An account picture at a fixed size (no shift while it loads); a tinted initial when there is none or it fails. Organizations are rounded squares, as on GitHub. */
export function Avatar({ src, login, org, size }: { src?: string; login: string; org?: boolean; size?: number }) {
  const fallback = useSetting("ui.sources.avatar_size");
  const px = size ?? fallback;
  const [broken, setBroken] = useState(false);
  const shape = org ? "rounded-[28%]" : "rounded-full";
  if (src && !broken)
    return (
      <img
        src={`${src}${src.includes("?") ? "&" : "?"}s=${px * 2}`}
        width={px}
        height={px}
        alt=""
        loading="lazy"
        decoding="async"
        onError={() => setBroken(true)}
        className={cn("shrink-0 bg-surface-3 object-cover", shape)}
        style={{ width: px, height: px }}
      />
    );
  let h = 0;
  for (const c of login) h = (h * 31 + c.charCodeAt(0)) % 360;
  return (
    <span
      aria-hidden
      className={cn("grid shrink-0 place-items-center font-medium text-on-accent/90 select-none", shape)}
      style={{ width: px, height: px, fontSize: Math.round(px * 0.5), background: `oklch(0.5 0.09 ${h})` }}
    >
      {login.charAt(0).toUpperCase()}
    </span>
  );
}

/** Opens Create GitHub App: who can install it, the addresses GitHub gets, then the manifest post. */
export function CreateAppButton({ size = "sm", disabled }: { size?: "xs" | "sm" | "md"; disabled?: string }) {
  return (
    <div className="flex flex-col items-start gap-1.5">
      <Button variant="primary" size={size} disabled={!!disabled} onClick={openCreateApp}>
        <GitHubMark size={size === "md" ? 15 : 13} />
        Create GitHub App
      </Button>
      {disabled && <p className="text-2xs text-fg-subtle">{disabled}</p>}
    </div>
  );
}

/** Calm note when GitHub can't reach this server: pushes are polled instead of pushed. */
export function WebhookNote({ reachable, publicUrl, className }: { reachable: boolean; publicUrl?: string; className?: string }) {
  if (reachable) return null;
  return (
    <p className={cn("flex gap-2 text-xs text-pretty text-fg-subtle", className)}>
      <Info size={13} aria-hidden className="mt-px shrink-0" />
      <span>
        GitHub can't reach {publicUrl ? <span className="font-mono text-[11px] text-fg-muted">{publicUrl}</span> : "this address"}, so Kild checks for pushes every minute instead of
        instantly. Set{" "}
        <Link to="/settings" search={{ q: "build.webhook_url" }} className="font-mono text-[11px] text-accent hover:underline">
          build.webhook_url
        </Link>{" "}
        to a public https address (a tunnel name works), then use Update URLs on the App to get instant deploys.
      </span>
    </p>
  );
}

/** "Connected as @octo" with Disconnect, or a Connect button. Deploying never needs it. */
export function AccountChip({ account, connectUrl, compact }: { account: GitHubAccount | null; connectUrl: string; compact?: boolean }) {
  if (account)
    return (
      <span className="inline-flex min-w-0 items-center gap-1.5 text-xs text-fg-muted">
        <span className="truncate">
          {compact ? "" : "Connected as "}
          <span className="text-fg">@{account.login}</span>
        </span>
        {!compact && (
          <Button size="xs" variant="ghost" onClick={() => disconnectGitHub(account.login, account.providerId)}>
            Disconnect
          </Button>
        )}
      </span>
    );
  if (!connectUrl) return null;
  return (
    <Button size="xs" variant={compact ? "ghost" : "secondary"} onClick={() => connectGitHub()}>
      <GitHubMark size={12} />
      {compact ? "Connect to see yours first" : "Connect your GitHub account"}
    </Button>
  );
}
