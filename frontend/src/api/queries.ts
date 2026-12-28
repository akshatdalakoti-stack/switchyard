import { useQuery } from "@tanstack/react-query";
import { api } from "./client";
import type { Gateway, Overview } from "./types";

// Queries more than one view reads. One key each, so the sidebar, the
// overview and the gateways page share a single cached response.

/** Payment analytics for the last 24 hours. */
export function useOverview() {
  return useQuery({
    queryKey: ["overview"],
    queryFn: () => api<Overview>("/api/v1/analytics/overview?hours=24"),
    refetchInterval: 15_000,
    meta: { live: true },
  });
}

/** Gateways with their breakers and 24-hour statistics. The fastest interval among the views open wins. */
export function useGateways(refetchInterval = 3_000) {
  return useQuery({
    queryKey: ["gateways"],
    queryFn: () => api<{ data: Gateway[] }>("/api/v1/gateways"),
    refetchInterval,
  });
}
