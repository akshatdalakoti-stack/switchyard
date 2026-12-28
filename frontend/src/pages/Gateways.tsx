import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api, ApiError } from "../api/client";
import { useGateways, useOverview } from "../api/queries";
import type { Gateway } from "../api/types";
import { useAuth } from "../auth/AuthContext";
import { RoutingYard } from "../components/RoutingYard";
import { PageTitle } from "../components/Shell";
import { ErrorNote, Facts, Lamp, Loading, Panel, type Signal } from "../components/ui";
import { int, money, ms, pct, time } from "../lib/format";

const BREAKER: Record<Gateway["breaker"]["state"], [Signal, string]> = {
  CLOSED: ["go", "Running"],
  HALF_OPEN: ["caution", "Probing"],
  OPEN: ["stop", "Breaker open"],
};

// Score terms in the validated categorical order (blue, magenta, violet).
const TERMS = [
  { key: "success_term", label: "Reliability", color: "var(--s1)" },
  { key: "fee_term", label: "Fee", color: "var(--s2)" },
  { key: "latency_term", label: "Speed", color: "var(--s3)" },
] as const;

function ScoreBar({ g }: { g: Gateway }) {
  return (
    <div>
      <div className="mb-1 flex items-baseline justify-between">
        <span className="text-sm text-muted">Routing score for a 100.00 payment</span>
        <span className="text-xl font-medium">{g.live.score.toFixed(3)}</span>
      </div>
      <div className="flex h-3 gap-[2px] overflow-hidden rounded-sm bg-rule-soft" role="img" aria-label={`Score ${g.live.score.toFixed(3)}`}>
        {TERMS.map((t) => (
          <div key={t.key} style={{ width: `${g.live[t.key] * 100}%`, background: t.color }} />
        ))}
      </div>
      <div className="mt-1.5 flex flex-wrap gap-x-4 text-sm">
        {TERMS.map((t) => (
          <span key={t.key} className="inline-flex items-center gap-1.5 text-muted">
            <span className="inline-block h-2.5 w-2.5 rounded-sm" style={{ background: t.color }} aria-hidden="true" />
            {t.label} <span className="text-ink">{g.live[t.key].toFixed(3)}</span>
          </span>
        ))}
      </div>
    </div>
  );
}

function Simulation({ g }: { g: Gateway }) {
  const qc = useQueryClient();
  const sim = g.simulation!;
  const [rate, setRate] = useState(Math.round(sim.failure_rate * 100));
  const [latency, setLatency] = useState(sim.extra_latency_ms);
  const [error, setError] = useState("");
  const save = useMutation({
    mutationFn: (body: Gateway["simulation"]) => api(`/api/v1/gateways/${g.name}/simulation`, { method: "PUT", body }),
    onSuccess: () => {
      setError("");
      qc.invalidateQueries({ queryKey: ["gateways"] });
    },
    onError: (e) => setError(e instanceof ApiError ? e.message : "The API could not be reached."),
  });
  const apply = (outage: boolean) => save.mutate({ outage, failure_rate: rate / 100, extra_latency_ms: latency });

  return (
    <div className="space-y-2 border-t border-rule-soft pt-3">
      <div className="text-sm text-muted">Fault injection (simulated gateway)</div>
      <div className="flex flex-wrap items-center gap-x-5 gap-y-2 text-[15px]">
        <label className="flex items-center gap-2">
          Error rate
          <input type="range" min={0} max={100} step={1} value={rate} onChange={(e) => setRate(Number(e.target.value))} />
          <span className="w-10 text-right">{rate}%</span>
        </label>
        <label className="flex items-center gap-2">
          Extra latency
          <input type="range" min={0} max={2000} step={50} value={latency} onChange={(e) => setLatency(Number(e.target.value))} />
          <span className="w-16 text-right">{latency} ms</span>
        </label>
      </div>
      <div className="flex flex-wrap gap-2">
        <button className="btn" onClick={() => apply(sim.outage)} disabled={save.isPending}>
          Apply
        </button>
        <button className={`btn ${sim.outage ? "" : "border-stop text-stop"}`} onClick={() => apply(!sim.outage)} disabled={save.isPending}>
          {sim.outage ? "End outage" : "Simulate outage"}
        </button>
      </div>
      {error && <p className="text-sm text-stop">{error}</p>}
    </div>
  );
}

export function GatewaysPage() {
  const { can } = useAuth();
  const q = useGateways(2_000);
  const overview = useOverview();
  const shares = Object.fromEntries((overview.data?.gateways ?? []).map((g) => [g.gateway, g.share]));
  if (q.isError) return <ErrorNote error={q.error} onRetry={() => q.refetch()} />;
  if (!q.data) return <Loading />;
  const routable = q.data.data.filter((g) => g.routable).sort((a, b) => b.live.score - a.live.score);
  const legacy = q.data.data.filter((g) => !g.routable);

  return (
    <>
      <PageTitle title="Gateways">
        <span className="text-muted">Ranked by routing score · the best healthy gateway gets the next payment</span>
      </PageTitle>
      <Panel title="Routing yard" aside="Live from the event stream" className="mb-4">
        <div className="px-2 py-3">
          <RoutingYard gateways={q.data.data} shares={shares} />
        </div>
      </Panel>
      <div className="grid gap-4 lg:grid-cols-2 2xl:grid-cols-3">
        {routable.map((g, i) => {
          const [sig, label] = BREAKER[g.breaker.state];
          const s = g.stats_24h;
          return (
            <Panel
              key={g.name}
              title={
                <span className="flex items-center gap-3">
                  {g.name}
                  {i === 0 && g.breaker.state !== "OPEN" && <span className="rounded border border-go px-1.5 text-sm text-go">Preferred</span>}
                </span>
              }
              aside={<Lamp signal={g.simulation?.outage ? "stop" : sig} label={g.simulation?.outage ? "Outage (simulated)" : label} pulse={g.breaker.state !== "CLOSED"} />}
            >
              <div className="space-y-4 p-4">
                <ScoreBar g={g} />
                <Facts
                  rows={[
                    ["Fees", `${(g.fees.basis_points / 100).toFixed(2)}% + ${g.fees.fixed} (minor units)`],
                    ["Live success rate", pct(g.live.success_rate)],
                    ["Live latency", ms(g.live.latency_ms)],
                    ["Breaker", `${g.breaker.recent_calls === 0 ? "No calls since it last reset" : `${g.breaker.recent_failures} of last ${g.breaker.recent_calls} calls failed`}${g.breaker.retry_at && g.breaker.state !== "CLOSED" ? ` · probe at ${time(g.breaker.retry_at)}` : ""}`],
                    ["24h calls", `${int(s.attempts)} · ${int(s.approved)} approved, ${int(s.declined)} declined, ${int(s.errors)} errors, ${int(s.timeouts)} timeouts`],
                    ["24h latency", `average ${ms(s.avg_latency_ms)} · p95 ${ms(s.p95_latency_ms)}`],
                    ["24h captured", s.captured.length ? s.captured.map((c) => money(c.amount, c.currency)).join(" · ") : "—"],
                    ["24h gateway fees", s.captured.length ? s.captured.map((c) => money(c.gateway_fees, c.currency)).join(" · ") : "—"],
                  ]}
                />
                {can("gateways:manage") && g.simulation && <Simulation g={g} />}
              </div>
            </Panel>
          );
        })}
      </div>
      {legacy.length > 0 && (
        <p className="mt-4 text-sm text-muted">
          Not routable, kept for refunds of earlier payments: {legacy.map((g) => g.name).join(", ")}.
        </p>
      )}
    </>
  );
}
