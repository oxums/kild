// What an exported picture carries with it (D452): the services' real icons and
// the fonts, all as data inside the file. An SVG shown through <img>, as in a
// README, loads nothing from outside, and a PNG is made from exactly such an SVG.
import type { Icon } from "@/api/types";
import { twemojiSrc } from "@/panel/emoji";
import { loadLucidePack, lucideSvg, svglReady, svglSrc } from "@/panel/icons";
import { cssHex } from "@/theme/colors";
import { getSetting } from "@/settings/store";
import { esc, type ExportAssets, type Measure } from "./export";
import { brands, iconColor } from "./NodeIcon";

const PICTURES = /^image\/(png|jpeg|gif|webp|avif|svg\+xml|x-icon|vnd\.microsoft\.icon)$/;

/** A file as a data URL. Its type is never taken over as it came: whoever may edit a service chooses the address of its icon, and the picture gets published. */
async function dataUrl(url: string, as?: string): Promise<string> {
  const r = await fetch(url, { signal: AbortSignal.timeout(getSetting("ui.export.fetch_timeout")) });
  if (!r.ok) throw new Error(`${r.status} for ${url}`);
  const got = await r.blob();
  const type = as ?? got.type.split(";")[0]!.trim().toLowerCase();
  if (!as && !PICTURES.test(type)) throw new Error(`${url} is not a picture`);
  const blob = got.slice(0, got.size, type);
  return new Promise((res, rej) => {
    const f = new FileReader();
    f.addEventListener("load", () => res(f.result as string));
    f.addEventListener("error", () => rej(f.error ?? new Error("The browser couldn't read the file")));
    f.readAsDataURL(blob);
  });
}

const image = (href: string, clip = "") => `<image width="24" height="24" href="${esc(href)}"${clip}/>`;

/** An icon as markup in a 24-unit box, as NodeIcon draws it. Whatever can't be loaded becomes the coloured tile. */
export async function iconMarkup(icon: Icon | undefined, name: string, light: boolean, muted: string): Promise<string> {
  try {
    if (icon?.kind === "emoji") {
      const src = await twemojiSrc(icon.value);
      if (src) return image(await dataUrl(src));
    } else if (icon?.kind === "svgl") {
      const dark = await svglSrc(icon.value);
      const src = svglReady(icon.value, light) ?? dark;
      if (src) return image(await dataUrl(src));
    } else if (icon?.kind === "upload") {
      return image(await dataUrl(icon.value), ` preserveAspectRatio="xMidYMid slice" style="clip-path:inset(0 round 5px)"`);
    } else if (icon?.kind === "lucide") {
      await loadLucidePack();
      const inner = lucideSvg(icon.value);
      if (inner) return `<g transform="translate(1.8 1.8) scale(.85)" fill="none" stroke="${icon.color ? cssHex(icon.color) : muted}" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">${inner}</g>`;
    }
  } catch {
    // Offline, or an upload from an address that refuses: the tile stands in.
  }
  const brand = icon?.kind === "svgl" ? brands[icon.value.toLowerCase()] : undefined;
  const ink = brand?.dark ? "#111111" : "#ffffff";
  const mark = brand?.mark ?? (Array.from(new Intl.Segmenter().segment(name.replace(/\p{Cc}/gu, "").trim()), (x) => x.segment)[0] ?? "?").toUpperCase();
  const glyph = brand?.path
    ? `<path transform="translate(4.6 4.6) scale(.62)" d="${brand.path}" fill="${ink}"/>`
    : `<text x="12" y="${mark.length > 1 ? 15.6 : 16.7}" text-anchor="middle" font-size="${mark.length > 1 ? 10 : 13}" font-weight="700" fill="${ink}">${esc(mark)}</text>`;
  return `<rect width="24" height="24" rx="6.7" fill="${cssHex(icon?.color ?? brand?.color ?? iconColor(icon, name))}"/>${glyph}`;
}

/** Does a unicode-range ("U+0000-00FF, U+0131") hold one of these characters? */
export function inRange(range: string, chars: ReadonlySet<number>): boolean {
  if (!range.trim()) return true;
  return range.split(",").some((part) => {
    const m = /U\+([0-9a-f?]+)(?:-([0-9a-f]+))?/i.exec(part);
    if (!m) return false;
    const lo = parseInt(m[1]!.replace(/\?/g, "0"), 16);
    const hi = parseInt(m[2] ?? m[1]!.replace(/\?/g, "f"), 16);
    return [...chars].some((c) => c >= lo && c <= hi);
  });
}

const unquote = (s: string) => s.trim().replace(/^["']|["']$/g, "");

/** @font-face rules with their files inside, for the families in `font` this page has, and only the parts `text` needs. */
async function fontCss(font: string, text: string): Promise<string> {
  const families = new Set(font.split(",").map(unquote));
  const chars = new Set([...text].map((c) => c.codePointAt(0)!));
  const faces: Promise<string>[] = [];
  for (const sheet of document.styleSheets) {
    let rules: CSSRuleList;
    try {
      rules = sheet.cssRules;
    } catch {
      continue; // a browser extension's sheet, from elsewhere
    }
    for (const r of rules) {
      if (!(r instanceof CSSFontFaceRule)) continue;
      const get = (k: string) => r.style.getPropertyValue(k).trim();
      const src = /url\(\s*["']?([^"')]+)/.exec(get("src"))?.[1];
      if (!src || !families.has(unquote(get("font-family"))) || get("font-style") === "italic" || !inRange(get("unicode-range"), chars)) continue;
      const range = get("unicode-range");
      faces.push(
        dataUrl(new URL(src, sheet.href ?? location.href).href, "font/woff2").then(
          (d) => `@font-face{font-family:"${unquote(get("font-family"))}";font-weight:${get("font-weight") || "400"};src:url(${d}) format("woff2");${range && `unicode-range:${range}`}}`,
          () => "", // the next family stands in
        ),
      );
    }
  }
  return (await Promise.all(faces)).join("");
}

let ctx: CanvasRenderingContext2D | null = null;

export async function loadAssets(items: readonly { id: string; name: string; icon?: Icon }[], text: string, o: { font: string; light: boolean; muted: string }): Promise<ExportAssets> {
  const [css, marks] = await Promise.all([
    fontCss(o.font, text),
    Promise.all(items.map(async (i) => [i.id, await iconMarkup(i.icon, i.name, o.light, o.muted)] as const)),
    // Texts are measured in the font they are drawn in.
    document.fonts.load(`600 15px ${o.font}`, text).catch(() => []),
    document.fonts.load(`400 12px ${o.font}`, text).catch(() => []),
  ]);
  ctx ??= document.createElement("canvas").getContext("2d");
  const measure: Measure = (t, size, bold) => {
    if (!ctx) return t.length * size * 0.6;
    ctx.font = `${bold ? 600 : 400} ${size}px ${o.font}`;
    return ctx.measureText(t).width;
  };
  return { icons: new Map(marks), fontCss: css, measure };
}
