// A resource's icon at a fixed square size (so nothing shifts while a pack
// loads). Lucide and SVGL come from the embedded packs (panel/icons.ts): Lucide
// inline (it takes the colour), SVGL as the logo image. A logo SVGL doesn't have
// (or a resource without an icon) is a brand-tinted monogram tile; the `brands`
// table also feeds wire colours (brand.ts).
import type { LucideIcon } from "lucide-react";
import { useEffect, useSyncExternalStore } from "react";
import type { Icon } from "@/api/types";
import { cn } from "@/lib/cn";
import { lucideSvg, subscribeSvgl, svglReady, svglSrc, useLucidePack } from "@/panel/icons";
import { Twemoji } from "@/panel/Twemoji";
import { useTheme } from "@/theme/theme";
import { osLogos } from "@/vm/logos";

export interface Brand {
  name: string;
  color: string;
  /** Monogram on the tile. */
  mark: string;
  /** The logo itself, one path in a 24-unit box, drawn on the tile instead of the monogram. */
  path?: string;
  /** Dark text on light brands. */
  dark?: boolean;
}

export const brands: Record<string, Brand> = {
  redis: { name: "Redis", color: "#DC382D", mark: "R" },
  postgresql: { name: "PostgreSQL", color: "#4169E1", mark: "Pg" },
  postgres: { name: "PostgreSQL", color: "#4169E1", mark: "Pg" },
  mysql: { name: "MySQL", color: "#00758F", mark: "My" },
  mariadb: { name: "MariaDB", color: "#C0765A", mark: "Ma" },
  mongodb: { name: "MongoDB", color: "#47A248", mark: "M" },
  couchdb: { name: "CouchDB", color: "#E42528", mark: "Co" },
  dragonfly: { name: "Dragonfly", color: "#8C4FF2", mark: "Df" },
  scylladb: { name: "ScyllaDB", color: "#1B9CE2", mark: "Sc" },
  clickhouse: { name: "ClickHouse", color: "#FAFF69", mark: "CH", dark: true },
  minio: { name: "MinIO", color: "#C72E49", mark: "Mi" },
  rabbitmq: { name: "RabbitMQ", color: "#FF6600", mark: "Rb" },
  nodejs: { name: "Node.js", color: "#5FA04E", mark: "N" },
  node: { name: "Node.js", color: "#5FA04E", mark: "N" },
  nextjs: { name: "Next.js", color: "#EDEDED", mark: "N", dark: true },
  react: { name: "React", color: "#61DAFB", mark: "R", dark: true },
  vue: { name: "Vue", color: "#41B883", mark: "V" },
  svelte: { name: "Svelte", color: "#FF3E00", mark: "S" },
  bun: { name: "Bun", color: "#FBF0DF", mark: "B", dark: true },
  deno: { name: "Deno", color: "#70FFAF", mark: "D", dark: true },
  python: { name: "Python", color: "#3776AB", mark: "Py" },
  django: { name: "Django", color: "#0C4B33", mark: "Dj" },
  go: { name: "Go", color: "#00ADD8", mark: "Go" },
  rust: { name: "Rust", color: "#CE422B", mark: "Rs" },
  docker: { name: "Docker", color: "#2496ED", mark: "D" },
  nginx: { name: "NGINX", color: "#009639", mark: "N" },
  safari: { name: "Safari", color: "#1A8CFF", mark: "S" },
  github: { name: "GitHub", color: "#F0F6FC", mark: "GH", dark: true },
  valkey: { name: "Valkey", color: "#6983FF", mark: "Vk" },
  sqlite: { name: "SQLite", color: "#0F80CC", mark: "Sq" },
  mssql: { name: "SQL Server", color: "#CC2927", mark: "Ms" },
  cassandra: { name: "Cassandra", color: "#1287B1", mark: "Ca" },
  elasticsearch: { name: "Elasticsearch", color: "#00BFB3", mark: "Es" },
  meilisearch: { name: "Meilisearch", color: "#FF5CAA", mark: "Me" },
  supabase: { name: "Supabase", color: "#3ECF8E", mark: "Sb" },
  kafka: { name: "Kafka", color: "#231F20", mark: "K" },
  nats: { name: "NATS", color: "#27AAE1", mark: "N" },
  caddy: { name: "Caddy", color: "#1F88C0", mark: "Cd" },
  traefik: { name: "Traefik", color: "#24A1C1", mark: "T" },
  grafana: { name: "Grafana", color: "#F46800", mark: "G" },
  prometheus: { name: "Prometheus", color: "#E6522C", mark: "P" },
  typescript: { name: "TypeScript", color: "#3178C6", mark: "TS" },
  javascript: { name: "JavaScript", color: "#F7DF1E", mark: "JS", dark: true },
  java: { name: "Java", color: "#ED8B00", mark: "J" },
  php: { name: "PHP", color: "#777BB4", mark: "P" },
  laravel: { name: "Laravel", color: "#FF2D20", mark: "L" },
  ruby: { name: "Ruby", color: "#CC342D", mark: "Rb" },
  rails: { name: "Rails", color: "#D30001", mark: "Ra" },
  dotnet: { name: ".NET", color: "#512BD4", mark: ".N" },
  elixir: { name: "Elixir", color: "#4B275F", mark: "Ex" },
  angular: { name: "Angular", color: "#DD0031", mark: "A" },
  nuxt: { name: "Nuxt", color: "#00DC82", mark: "Nx" },
  astro: { name: "Astro", color: "#BC52EE", mark: "As" },
  vite: { name: "Vite", color: "#646CFF", mark: "V" },
  fastapi: { name: "FastAPI", color: "#009688", mark: "F" },
  spring: { name: "Spring", color: "#6DB33F", mark: "Sp" },
  wordpress: { name: "WordPress", color: "#21759B", mark: "W" },
  n8n: { name: "n8n", color: "#EA4B71", mark: "n8" },
  ...osLogos,
};

/** A pleasant hue from any string, for icons without a brand colour. */
function hashHue(s: string): number {
  let h = 0;
  for (let i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) | 0;
  return Math.abs(h) % 360;
}

/** Tile colour for an svgl logo (hashed hue when the brand is unknown). */
export function iconColor(icon: Icon | undefined, name: string): string {
  if (icon?.kind === "svgl") {
    const b = brands[icon.value.toLowerCase()];
    if (b) return b.color;
  }
  return `oklch(0.72 0.12 ${hashHue(icon?.value || name)})`;
}

/** A Lucide icon from the pack, stroked with currentColor; an empty box of the same size while the pack loads. */
export function LucideGlyph({ name, size, strokeWidth = 2, className, style }: { name: string; size: number; strokeWidth?: number; className?: string; style?: React.CSSProperties }) {
  const pack = useLucidePack();
  const inner = pack ? lucideSvg(name) : undefined; // store-read-ok: keyed on pack, the only state lucideSvg reads
  return (
    <svg
      aria-hidden
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={strokeWidth}
      strokeLinecap="round"
      strokeLinejoin="round"
      className={cn("shrink-0", className)}
      style={style}
      // the pack is ours (built from lucide-static by tools/icons/pack.ts), never user input
      dangerouslySetInnerHTML={inner ? { __html: inner } : undefined}
    />
  );
}

/** An SVGL logo's URL for the theme's background: string, null (SVGL has none) or undefined (loading; starts the load). */
export function useSvglLogo(slug: string | undefined): string | null | undefined {
  const light = useTheme() === "light";
  const src = useSyncExternalStore(subscribeSvgl, () => (slug ? svglReady(slug, light) : null));
  useEffect(() => {
    if (slug && src === undefined) void svglSrc(slug);
  }, [slug, src]);
  return src;
}

export function NodeIcon({ icon, name, size = 20, className }: { icon: Icon | undefined; name: string; size?: number; className?: string }) {
  const box = { width: size, height: size };
  const kind = icon?.kind;
  if (kind === "emoji") return <Twemoji e={icon!.value} size={size} className={className} />;
  if (kind === "lucide")
    return (
      <span aria-hidden className={cn("grid shrink-0 place-items-center text-fg-muted transition-[color] duration-[calc(200ms*var(--k-dur,1))] ease-out", className)} style={icon!.color ? { ...box, color: icon!.color } : box}>
        <LucideGlyph name={icon!.value} size={size * 0.85} strokeWidth={1.9} />
      </span>
    );
  if (kind === "svgl") return <SvglIcon icon={icon!} name={name} size={size} className={className} />;
  if (kind === "upload")
    return <img alt="" src={icon!.value} width={size} height={size} className={cn("shrink-0 rounded-[22%] object-cover", className)} />;
  return <Tile icon={icon} name={name} size={size} className={className} />;
}

const brandIcons = new Map<string, LucideIcon>();
/** A brand logo drawn like a menu row's or button's icon (as emojiIcon does for emojis). Lucide-only props are ignored. */
export function brandIcon(slug: string): LucideIcon {
  let C = brandIcons.get(slug);
  if (!C) {
    const Logo = ({ size = 14 }: { size?: number }) => <NodeIcon icon={{ kind: "svgl", value: slug }} name={brands[slug]?.name ?? slug} size={size + 2} />;
    Logo.displayName = `Brand(${slug})`;
    C = Logo as unknown as LucideIcon;
    brandIcons.set(slug, C);
  }
  return C;
}

function SvglIcon({ icon, name, size, className }: { icon: Icon; name: string; size: number; className?: string }) {
  const src = useSvglLogo(icon.value);
  if (src === null) return <Tile icon={icon} name={name} size={size} className={className} />;
  return (
    <span aria-hidden className={cn("grid shrink-0 place-items-center", className)} style={{ width: size, height: size }}>
      {/* inline size: Tailwind's preflight sets img height:auto, which let tall logos (MongoDB) overflow */}
      {src && <img src={src} alt="" style={{ width: Math.round(size * 0.9), height: Math.round(size * 0.9) }} draggable={false} decoding="async" className="k-emoji-in object-contain" />}
    </span>
  );
}

function Tile({ icon, name, size, className }: { icon: Icon | undefined; name: string; size: number; className?: string }) {
  const box = { width: size, height: size };
  const brand = icon?.kind === "svgl" ? brands[icon.value.toLowerCase()] : undefined;
  const color = icon?.color ?? brand?.color ?? iconColor(icon, name);
  const mark = brand?.mark ?? (name.trim()[0] ?? "?").toUpperCase();
  return (
    <span
      aria-hidden
      className={cn("k-icon-tile grid shrink-0 place-items-center font-display leading-none select-none", className)}
      style={{
        ...box,
        fontSize: size * (mark.length > 1 ? 0.42 : 0.55),
        borderRadius: size * 0.28,
        color: brand?.dark ? "#111" : "#fff",
        background: `linear-gradient(160deg, color-mix(in oklab, ${color} 82%, white), ${color} 55%, color-mix(in oklab, ${color} 78%, black))`,
      }}
    >
      {brand?.path ? (
        <svg width={size * 0.62} height={size * 0.62} viewBox="0 0 24 24" fill="currentColor">
          <path d={brand.path} />
        </svg>
      ) : (
        mark
      )}
    </span>
  );
}
