import { useQuery } from "@tanstack/react-query";
import { api, ApiError } from "../api/client";
import type { Health } from "../api/types";
import { PageTitle } from "../components/Shell";
import { Board, ErrorNote, Facts, Figure, Lamp, Loading, Panel } from "../components/ui";
import { useEventStream } from "../hooks/useEventStream";
import { time } from "../lib/format";

const DESCRIPTION: Record<string, string> = {
  postgres: "Payments, ledger and outbox: the source of truth",
  redis: "Rate limits, login throttling, idempotency fast path",
  kafka: "Event stream broker",
  outbox: "Events waiting to be published (stalled after 2 minutes)",
};

function uptime(s: number) {
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  return d ? `${d}d ${h}h` : h ? `${h}h ${m}m` : `${m}m ${s % 60}s`;
}

export function HealthPage() {
  // /health answers 503 when degraded but still sends the full report.
  const q = useQuery({
    queryKey: ["health"],
    queryFn: async () => {
      try {
        return await api<Health>("/health");
      } catch (e) {
        if (e instanceof ApiError && e.status === 503) {
          const res = await fetch("/health");
          return (await res.json()) as Health;
        }
        throw e;
      }
    },
    refetchInterval: 5_000,
  });
  const stream = useEventStream();
  if (q.isError) return <ErrorNote error={q.error} onRetry={() => q.refetch()} />;
  if (!q.data) return <Loading />;
  const h = q.data;
  const components = Object.entries(h.components).sort(([a], [b]) => a.localeCompare(b));

  return (
    <>
      <PageTitle title="System health">
        <span className="text-muted">Checked {time(h.checked_at)} · every 5 seconds</span>
      </PageTitle>
      <Board>
        <Figure label="API" value={h.status === "up" ? "Up" : h.status === "draining" ? "Draining" : "Degraded"} tone={h.status === "up" ? "go" : "stop"} />
        <Figure label="Uptime" value={uptime(h.uptime_seconds)} />
        <Figure label="Dependencies up" value={`${components.filter(([, c]) => c.status === "up").length} of ${components.length}`} />
        <Figure label="Live stream" value={stream.state === "live" ? "Connected" : "Disconnected"} tone={stream.state === "live" ? "go" : "caution"} note={`${stream.perMinute} events in the last minute`} />
        <Figure label="Version" value={h.build.version} note={`${h.build.go_version}${h.build.commit ? ` · ${h.build.commit}` : ""}`} />
      </Board>
      <Panel className="mt-4" title="Dependencies">
        <ul className="divide-y divide-rule-soft">
          {components.map(([name, c]) => (
            <li key={name} className="grid grid-cols-1 gap-1 px-4 py-3 sm:grid-cols-[160px_1fr_100px] sm:items-baseline">
              <Lamp signal={c.status === "up" ? "go" : "stop"} label={<span className="text-ink">{name}</span>} />
              <span className="text-muted">
                {DESCRIPTION[name] ?? ""}
                {c.error && <span className="block text-stop">{c.error}</span>}
              </span>
              <span className="text-right text-muted">{c.latency_ms.toFixed(1)} ms</span>
            </li>
          ))}
        </ul>
      </Panel>
      <Panel className="mt-4" title="Service">
        <div className="p-4">
          <Facts
            rows={[
              ["Service", h.service],
              ["Build", `${h.build.version} (${h.build.go_version})`],
              ["Event stream", `${stream.state} · ${stream.events.length} events held in this browser`],
            ]}
          />
        </div>
      </Panel>
    </>
  );
}
