import { useQuery } from "@tanstack/react-query";
import { Bar, BarChart, CartesianGrid, Legend, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { api } from "../api/client";
import type { Gateway, Overview as OverviewData } from "../api/types";
import { PageTitle } from "../components/Shell";
import { RoutingYard } from "../components/RoutingYard";
import { Board, Empty, ErrorNote, Figure, Loading, Panel } from "../components/ui";
import { useEventStream } from "../hooks/useEventStream";
import { humanize, int, merchantName, money, ms, pct, time } from "../lib/format";

const EVENT_LABEL: Record<string, string> = {
  PaymentCreated: "Created",
  PaymentProcessed: "Captured",
  PaymentFailed: "Failed",
  FraudDetected: "Fraud flag",
  PaymentRefunded: "Refunded",
};

export function OverviewPage() {
  const overview = useQuery({
    queryKey: ["overview"],
    queryFn: () => api<OverviewData>("/api/v1/analytics/overview?hours=24"),
    refetchInterval: 15_000,
    meta: { live: true },
  });
  const gateways = useQuery({
    queryKey: ["gateways"],
    queryFn: () => api<{ data: Gateway[] }>("/api/v1/gateways"),
    refetchInterval: 3_000,
  });
  const { events } = useEventStream();

  const o = overview.data;
  const lead = o?.volume[0];
  const shares = Object.fromEntries((o?.gateways ?? []).map((g) => [g.gateway, g.share]));

  return (
    <>
      <PageTitle title="Payment traffic">
        <span className="text-muted">Last 24 hours{o && ` · updated ${time(o.generated_at)}`}</span>
      </PageTitle>

      {overview.isError ? (
        <Panel>
          <ErrorNote error={overview.error} onRetry={() => overview.refetch()} />
        </Panel>
      ) : !o ? (
        <Loading />
      ) : (
        <Board>
          <Figure label="Payments" value={int(o.totals.payments)} note={`${int(o.totals.in_flight)} in flight`} />
          <Figure
            label="Success rate"
            value={pct(o.success_rate)}
            tone={o.success_rate >= 0.9 ? "go" : o.success_rate >= 0.75 ? "caution" : "stop"}
            note={`${int(o.totals.failed)} failed`}
          />
          <Figure label="Processing time (p95)" value={ms(o.p95_processing_ms)} note={`average ${ms(o.avg_processing_ms)}`} />
          <Figure label="Fraud alerts" value={int(o.fraud.alerts)} tone={o.fraud.alerts ? "caution" : undefined} note={`${int(o.fraud.blocked)} blocked before charging`} />
          <Figure
            label="Captured"
            value={lead ? money(lead.captured, lead.currency) : "—"}
            note={o.volume.length > 1 ? `plus ${o.volume.length - 1} other currencies` : lead ? `${int(lead.count)} payments` : "no captures yet"}
          />
        </Board>
      )}

      <div className="mt-4 grid gap-4 xl:grid-cols-[minmax(0,1.6fr)_minmax(0,1fr)]">
        <Panel title="Routing yard" aside="Live from the event stream">
          <div className="px-2 py-3">
            {gateways.data ? <RoutingYard gateways={gateways.data.data} shares={shares} /> : gateways.isError ? <ErrorNote error={gateways.error} /> : <Loading />}
          </div>
        </Panel>

        <Panel title="Live events" aside={`${events.length} received`}>
          {events.length === 0 ? (
            <Empty title="Waiting for payments">Events appear here as soon as Kafka delivers them.</Empty>
          ) : (
            <ul className="max-h-[330px] divide-y divide-rule-soft overflow-y-auto">
              {events.slice(0, 30).map((e) => (
                <li key={e.id} className="grid grid-cols-[72px_88px_1fr_auto] items-baseline gap-3 px-4 py-1.5 text-[15px]">
                  <span className="text-muted">{time(e.occurred_at)}</span>
                  <span
                    className={
                      e.type === "PaymentFailed" ? "text-stop" : e.type === "FraudDetected" ? "text-caution" : e.type === "PaymentProcessed" ? "text-go" : "text-muted"
                    }
                  >
                    {EVENT_LABEL[e.type]}
                  </span>
                  <span className="truncate text-muted">
                    {e.data.merchant_id ? merchantName(e.data.merchant_id) : e.data.payment_id.slice(0, 8)}
                    {e.data.failure_code ? ` · ${humanize(e.data.failure_code)}` : ""}
                    {e.data.level ? ` · ${e.data.level.toLowerCase()} risk` : ""}
                  </span>
                  <span>{e.data.amount !== undefined && e.data.currency ? money(e.data.amount, e.data.currency) : ""}</span>
                </li>
              ))}
            </ul>
          )}
        </Panel>
      </div>

      <div className="mt-4 grid gap-4 xl:grid-cols-[minmax(0,1.6fr)_minmax(0,1fr)]">
        <Panel title="Payments per hour" aside="Captured and failed, by hour created">
          <div className="h-[260px] px-2 py-3">
            {o && (
              <ResponsiveContainer width="100%" height="100%">
                <BarChart data={o.hourly.map((h) => ({ ...h, label: new Date(h.hour).toLocaleTimeString(undefined, { hour: "2-digit" }) }))} barCategoryGap={2}>
                  <CartesianGrid vertical={false} stroke="var(--rule-soft)" />
                  <XAxis dataKey="label" tick={{ fill: "var(--muted)", fontSize: 12 }} tickLine={false} axisLine={{ stroke: "var(--rule)" }} interval={2} />
                  <YAxis tick={{ fill: "var(--muted)", fontSize: 12 }} tickLine={false} axisLine={false} width={36} allowDecimals={false} />
                  <Tooltip
                    cursor={{ fill: "var(--rule-soft)" }}
                    contentStyle={{ background: "var(--panel)", border: "1px solid var(--rule)", borderRadius: 4, color: "var(--ink)" }}
                    labelStyle={{ color: "var(--muted)" }}
                  />
                  <Legend wrapperStyle={{ color: "var(--muted)", fontSize: 14 }} />
                  <Bar dataKey="captured" name="Captured" stackId="a" fill="var(--go)" stroke="var(--panel)" strokeWidth={1} />
                  <Bar dataKey="failed" name="Failed" stackId="a" fill="var(--stop)" stroke="var(--panel)" strokeWidth={1} radius={[3, 3, 0, 0]} />
                </BarChart>
              </ResponsiveContainer>
            )}
          </div>
        </Panel>

        <Panel title="Why payments failed" aside="Last 24 hours">
          {!o ? (
            <Loading />
          ) : o.failure_codes.length === 0 ? (
            <Empty title="No failures">Every completed payment was captured.</Empty>
          ) : (
            <ul className="space-y-2 px-4 py-3">
              {o.failure_codes.map((f) => {
                const max = o.failure_codes[0].count;
                return (
                  <li key={f.code}>
                    <div className="flex justify-between text-[15px]">
                      <span>{humanize(f.code)}</span>
                      <span className="text-muted">{int(f.count)}</span>
                    </div>
                    <div className="mt-1 h-1.5 rounded-full bg-rule-soft">
                      <div className="h-1.5 rounded-full bg-stop" style={{ width: `${(f.count / max) * 100}%` }} />
                    </div>
                  </li>
                );
              })}
            </ul>
          )}
        </Panel>
      </div>
    </>
  );
}
