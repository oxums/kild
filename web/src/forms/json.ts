// The "json" widget's parser: text → value, or what's wrong with it.
// Empty text clears the field (undefined); garbage never reaches onChange.

export type JsonParse = { value: unknown } | { error: string };

export function parseJsonField(text: string, type?: string): JsonParse {
  if (!text.trim()) return { value: undefined };
  let v: unknown;
  try {
    v = JSON.parse(text);
  } catch (e) {
    const why = e instanceof Error ? e.message : String(e);
    return { error: `Not valid JSON (${why}). Keys and text need double quotes, and there is no comma after the last item.` };
  }
  if (type === "object" && (v === null || typeof v !== "object" || Array.isArray(v)))
    return { error: "This needs a JSON object: wrap it in { }." };
  if (type === "array" && !Array.isArray(v)) return { error: "This needs a JSON list: wrap it in [ ]." };
  return { value: v };
}

/** The text the widget shows for a value. */
export const jsonText = (v: unknown) => (v === undefined ? "" : JSON.stringify(v, null, 2));

/** Whether text already means this value (so an outside update doesn't overwrite what is being typed). */
export function sameJson(text: string, v: unknown): boolean {
  const r = parseJsonField(text);
  return "value" in r && JSON.stringify(r.value) === JSON.stringify(v);
}
