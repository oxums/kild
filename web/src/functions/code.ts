// The files' contents (D455). The dashboard knows a function's files by path,
// size and digest; what is in them is asked for here, by an editor that shows
// them, Copy contents or Download, never by going from screen to screen.
import { useQuery } from "@tanstack/react-query";
import { useEffect, useLayoutEffect, useRef } from "react";
import { ApiError } from "@/api/api";
import { errorText } from "@/panel/ops";
import { toast } from "@/ui/toast";
import { functionsApi, type FnFile } from "./api";
import { digestOf, isRef } from "./logic";

type Places = readonly ("workcopy" | "function")[];

/** files with what is in them: from your working copy, then from the saved and the fetched code. */
export async function withContents(id: string, files: readonly FnFile[], places: Places = ["workcopy", "function"]): Promise<FnFile[]> {
  let out = [...files];
  for (const place of places) {
    if (!out.some(isRef)) return out;
    const by = new Map((await functionsApi.code(id, place)).map((f) => [digestOf(f), f]));
    out = out.map((f) => fill(f, by.get(f.digest ?? "")));
  }
  const gone = out.find(isRef);
  if (gone) throw new ApiError(409, "The code changed meanwhile", `${gone.path} is not in the function any more as you last saw it: someone saved other code since. Reload the page to see theirs.`, "function_code_gone");
  return out;
}

const fill = (f: FnFile, from: FnFile | undefined): FnFile => (isRef(f) && from ? { path: f.path, content: from.content, encoding: from.encoding } : f);

/** One file with its content to `take`: Copy contents and Download. */
export async function withFile(id: string, f: FnFile, take: (f: FnFile) => unknown) {
  try {
    await take((await withContents(id, [f]))[0]!);
  } catch (e) {
    toast({ title: `Couldn't read ${f.path}`, description: errorText(e), tone: "danger" });
  }
}

/** What an open editor shows: loads the files it has no content for yet, once, and hands them to `put`. */
export function useContents(id: string, files: readonly FnFile[], put: (f: (files: FnFile[]) => FnFile[]) => void, places?: Places) {
  const missing = files.filter(isRef).map((f) => f.digest).join(" ");
  const q = useQuery({ queryKey: ["function-code", id, missing], queryFn: () => withContents(id, files.filter(isRef), places), enabled: !!missing, staleTime: Infinity, gcTime: 0, retry: false });
  const latest = useRef(put);
  useLayoutEffect(() => {
    latest.current = put;
  });
  const { data } = q;
  useEffect(() => {
    if (!data) return;
    const by = new Map(data.map((f) => [digestOf(f), f]));
    latest.current((l) => l.map((f) => fill(f, by.get(f.digest ?? ""))));
  }, [data]);
  return q;
}
