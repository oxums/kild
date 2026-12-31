// A build tool's logo: SVGL's when it has one, else one of assets/icons/tools in the
// text colour, so it reads in every theme (NOTICE.md there). A tool with neither, or
// one this page does not know yet, has two letters.
import { NodeIcon } from "@/canvas/NodeIcon";
import { cn } from "@/lib/cn";

const files = import.meta.glob<string>("../assets/icons/tools/*.svg", { eager: true, query: "?url", import: "default" });

export const LOGO: Record<string, string> = {
  turbo: "svgl:turborepo-icon",
  nx: "svgl:nx",
  moon: "moon",
  npm: "svgl:npm",
  pnpm: "svgl:pnpm",
  yarn: "svgl:yarn",
  bun: "svgl:bun",
  deno: "svgl:deno",
  next: "svgl:nextjs",
  webpack: "webpack",
  cargo: "svgl:rust",
  "cargo-target": "svgl:rust",
  uv: "svgl:uv",
  pip: "svgl:python",
  poetry: "poetry",
  go: "svgl:go",
  gradle: "gradle",
  maven: "maven",
  sbt: "svgl:scala",
  nuget: "nuget",
  composer: "composer",
  bundler: "rubygems",
  hex: "elixir",
  rebar3: "erlang",
  dart: "svgl:dart",
  bazel: "bazel",
  sccache: "mozilla",
};

export function ToolLogo({ id, name, size = 16, className }: { id: string; name: string; size?: number; className?: string }) {
  const logo = LOGO[id];
  if (logo?.startsWith("svgl:")) return <NodeIcon icon={{ kind: "svgl", value: logo.slice(5) }} name={name} size={size} className={className} />;
  const file = logo && files[`../assets/icons/tools/${logo}.svg`];
  if (!file)
    return (
      <span aria-hidden className={cn("grid shrink-0 place-items-center font-mono font-semibold text-fg-muted", className)} style={{ width: size, height: size, fontSize: size * 0.7 }}>
        {name.slice(0, 2)}
      </span>
    );
  return <span aria-hidden className={cn("block shrink-0 bg-fg", className)} style={{ width: size, height: size, mask: `url("${file}") center / contain no-repeat` }} />;
}
