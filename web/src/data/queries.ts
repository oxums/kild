// Query keys and hooks for the Data tab.
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { useSetting } from "@/settings/store";
import { db } from "./api";
import type { BrowseRequest } from "./types";

export const dk = {
  all: (id: string) => ["database", id] as const,
  /** `rev` changes when the resource's deployment does, so running/version refresh. */
  view: (id: string, rev = "") => ["database", id, "view", rev] as const,
  objects: (id: string) => ["database", id, "objects"] as const,
  browse: (id: string, req: BrowseRequest) => ["database", id, "browse", req.schema ?? "", req.name ?? "", req.key ?? "", req.pattern ?? ""] as const,
  extensions: (id: string) => ["database", id, "extensions"] as const,
  images: (id: string) => ["database", id, "images"] as const,
  upgrade: (id: string) => ["database", id, "upgrade"] as const,
  upgradePlan: (id: string, image: string, method: string) => ["database", id, "upgrade", "plan", image, method] as const,
  ha: (id: string) => ["database", id, "ha"] as const,
  haPlan: (id: string, replicas: number, synchronous: boolean) => ["database", id, "ha", "plan", replicas, synchronous] as const,
  haAsk: (id: string, action: string, to: string) => ["database", id, "ha", "ask", action, to] as const,
};

// A database answer is an answer: retrying a refused login or a syntax error only delays the message.
const once = { retry: false } as const;

export function useDatabase(id: string, rev: string) {
  return useQuery({ queryKey: dk.view(id, rev), queryFn: () => db.database(id), placeholderData: (prev) => prev, ...once });
}

export function useObjects(id: string, enabled: boolean) {
  return useQuery({ queryKey: dk.objects(id), queryFn: () => db.objects(id), enabled, staleTime: 15_000, ...once });
}

export function useBrowse(id: string, req: BrowseRequest | null) {
  const limit = useSetting("ui.data.page_size");
  return useInfiniteQuery({
    queryKey: dk.browse(id, req ?? {}),
    queryFn: ({ pageParam }) => db.browse(id, { ...req, cursor: pageParam, limit }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next || undefined,
    enabled: !!req,
    staleTime: 10_000,
    ...once,
  });
}

export function useExtensions(id: string, enabled: boolean) {
  return useQuery({ queryKey: dk.extensions(id), queryFn: () => db.extensions(id), enabled, ...once });
}

export function useDatabaseImages(id: string) {
  return useQuery({ queryKey: dk.images(id), queryFn: () => db.images(id), staleTime: 30_000, ...once });
}
