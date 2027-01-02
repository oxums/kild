import { QueryClient } from "@tanstack/react-query";
import { ApiError } from "@/api/api";
import { queryCache } from "./old-data";

export const queryClient = new QueryClient({
  queryCache,
  defaultOptions: {
    queries: {
      // Live events keep caches fresh, so refetch-on-focus would only add load.
      refetchOnWindowFocus: false,
      retry: (n, err) => !(err instanceof ApiError && ((err.status >= 400 && err.status < 500) || err.status === 501)) && n < 2,
    },
  },
});
