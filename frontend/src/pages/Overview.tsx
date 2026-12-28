import { useState } from "react";
import { Link } from "react-router-dom";
import { Bar, BarChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { useGateways, useOverview } from "../api/queries";
import type { Gateway, Overview as OverviewData, PaymentEvent } from "../api/types";
import { PageTitle } from "../components/Shell";
import { Chip, Empty, ErrorNote, Lamp, Loading, Panel, type Signal } from "../components/ui";
import { useEventStream, type StreamState } from "../hooks/useEventStream";
import { humanize, int, merchantName, money, ms, pct, time } from "../lib/format";

/** The success rate the console is held to. Below it, the overview asks for attention. */
const TARGET_SUCCESS = 0.9;

type Severity = "stop" | "caution";

interface Attention {
  key: string;
  severity: Severity;
  title: string;
  detail: string;
  meta?: string;
  action: { to: string; label: string };
}

const names = (xs: string[]) => (xs.length < 2 ? xs.join("") : `${xs.slice(0, -1).join(", ")} and ${xs[xs.length - 1]}`);

/** What an operator should look at now, most urgent first. Empty when all is well. */
function attentionItems(o: OverviewData, gateways: Gateway[], stream: StreamState): Attention[] {
  const items: Attention[] = [];
  const routable = gateways.filter((g) => g.routable);
  const allDown = routable.length > 1 && routable.every((g) => g.breaker.state === "OPEN");
  if (allDown) {
    const since = routable.map((g) => g.breaker.opened_at).filter((t): t is string => !!t).sort()[0];
    items.push({
      key: "gateways-down",
      severity: "stop",
      title: "No gateway is taking payments",
      detail: `The breakers of ${names(routable.map((g) => g.name))} are all open, so new payments fail until one recovers.`,
      meta: since ? `Since ${time(since)}` : undefined,
      action: { to: "/gateways", label: "Open gateways" },
    });
  }
  for (const g of allDown ? [] : routable) {
    const b = g.breaker;
    if (b.state === "OPEN") {
      const running = routable.filter((x) => x.name !== g.name && x.breaker.state === "CLOSED").map((x) => x.name);
      const cause = g.simulation?.outage
        ? "A simulated outage is switched on."
        : b.recent_calls > 0
          ? `Its breaker opened after ${b.recent_failures} of the last ${b.recent_calls} calls failed.`
          : "Its breaker is open.";
      items.push({
        key: `gateway-${g.name}`,
        severity: "stop",
        title: `${g.name} stopped taking payments`,
        detail: `${cause} ${running.length ? `${names(running)} ${running.length === 1 ? "is" : "are"} carrying its traffic.` : "No other gateway is running."}`,
        meta: b.opened_at ? `Outage since ${time(b.opened_at)}` : undefined,
        action: { to: "/gateways", label: `Open ${g.name}` },
      });
    } else if (b.state === "HALF_OPEN") {
      items.push({
        key: `gateway-${g.name}`,
        severity: "caution",
        title: `${g.name} is recovering`,
        detail: "Its breaker is sending trial payments before it takes full traffic again.",
        // retry_at is when trials could start; once it has passed, trials are under way.
        meta: b.retry_at && Date.parse(b.retry_at) > Date.now() ? `Next trial at ${time(b.retry_at)}` : undefined,
        action: { to: "/gateways", label: `Open ${g.name}` },
      });
    }
  }

  if (o.totals.payments > 0 && o.success_rate < TARGET_SUCCESS) {
    const [a, b] = o.failure_codes;
    const failed = int(o.totals.failed);
    items.push({
      key: "success-rate",
      severity: o.success_rate < 0.75 ? "stop" : "caution",
      title: `Success rate is ${pct(o.success_rate)}, under the ${pct(TARGET_SUCCESS, 0)} target`,
      detail: !a
        ? `${failed} payments failed.`
        : b
          ? `${humanize(a.code)} and ${humanize(b.code).toLowerCase()} account for ${int(a.count + b.count)} of the ${failed} failures.`
          : `${humanize(a.code)} accounts for ${int(a.count)} of the ${failed} failures.`,
      meta: `${failed} failed in 24 hours`,
      action: { to: "/transactions?status=FAILED", label: "See failed payments" },
    });
  }

  const review = o.fraud.alerts - o.fraud.blocked;
  if (review > 0) {
    items.push({
      key: "fraud-review",
      severity: "caution",
      title: `${int(review)} ${review === 1 ? "payment was" : "payments were"} sent for fraud review`,
      detail: o.fraud.blocked
        ? `${int(o.fraud.blocked)} more ${o.fraud.blocked === 1 ? "was" : "were"} blocked before charging and need no action.`
        : "None were blocked before charging.",
      action: { to: "/fraud", label: "Review alerts" },
    });
  }

  if (stream === "offline") {
    items.push({
      key: "stream",
      severity: "stop",
      title: "The live event stream is offline",
      detail: "The figures here still refresh every 15 seconds, but live events and the routing yard have stopped.",
      action: { to: "/health", label: "Open system health" },
    });
  }

  return items.sort((x, y) => (x.severity === y.severity ? 0 : x.severity === "stop" ? -1 : 1));
}

function SeverityMark({ severity }: { severity: Severity }) {
  return severity === "stop" ? (
    <span aria-hidden="true" className="block h-4 w-4 bg-stop" />
  ) : (
    <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true" className="block">
      <path d="M8 1.5 15 14.5H1Z" fill="none" stroke="var(--caution)" strokeWidth="2" strokeLinejoin="round" />
    </svg>
  );
}

function AttentionList({ items }: { items: Attention[] }) {
  if (items.length === 0) {
    return (
      <section aria-labelledby="attention-h" className="rounded-lg border border-rule bg-panel px-5 py-4">
        <h2 id="attention-h" className="text-xl font-semibold">
          <Lamp signal="go" label="Nothing needs attention" />
        </h2>
        <p className="mt-1 text-muted">Every gateway is running and the success rate is at or above the {pct(TARGET_SUCCESS, 0)} target.</p>
      </section>
    );
  }
  return (
    <section aria-labelledby="attention-h">
      <h2 id="attention-h" className="mb-3 text-[26px] font-semibold leading-tight">
        {items.length === 1 ? "1 thing needs attention" : `${items.length} things need attention`}
      </h2>
      <ul className="overflow-hidden rounded-lg border border-rule bg-panel">
        {items.map((it, i) => (
          <li
            key={it.key}
            className={`flex flex-wrap items-center gap-x-5 gap-y-3 px-5 py-4 ${i > 0 ? "border-t border-rule-soft" : ""} ${it.severity === "stop" ? "bg-stop-tint" : ""}`}
          >
            <div className="flex min-w-0 flex-[1_1_420px] gap-4">
              <span className="mt-1.5 shrink-0">
                <SeverityMark severity={it.severity} />
              </span>
              <div className="min-w-0">
                <p className={`font-semibold leading-snug ${it.severity === "stop" ? "text-[22px]" : "text-xl"}`}>
                  <span className="sr-only">{it.severity === "stop" ? "Urgent: " : "Warning: "}</span>
                  {it.title}
                </p>
                <p className="text-muted">{it.detail}</p>
              </div>
            </div>
            {it.meta && <p className={`shrink-0 font-semibold ${it.severity === "stop" ? "text-stop" : "text-caution"}`}>{it.meta}</p>}
            <Link to={it.action.to} className={`btn inline-flex min-h-11 items-center whitespace-nowrap font-medium ${i === 0 && it.severity === "stop" ? "btn-accent" : ""}`}>
              {it.action.label}
            </Link>
          </li>
        ))}
      </ul>
    </section>
  );
}

function Stat({ label, value, note, tone }: { label: string; value: string; note: string; tone?: Signal }) {
  const color = tone === "stop" ? "text-stop" : tone === "caution" ? "text-caution" : "";
  return (
    <div className="min-w-0 pt-3.5 pb-1.5">
      <p className="text-[15px] text-muted">{label}</p>
      <p className={`truncate text-[26px] font-semibold leading-tight sm:text-[32px] ${color}`}>{value}</p>
      <p className="text-[15px] text-muted">{note}</p>
    </div>
  );
}

const BREAKER: Record<Gateway["breaker"]["state"], [string, string]> = {
  CLOSED: ["text-go", "Running"],
  HALF_OPEN: ["text-caution", "Recovering"],
  OPEN: ["text-stop", "Breaker open"],
};

const EVENT: Record<PaymentEvent["type"], [string, string]> = {
  PaymentCreated: ["text-muted", "Created"],
  PaymentProcessed: ["text-go", "Captured"],
  PaymentFailed: ["text-stop", "Failed"],
  FraudDetected: ["text-caution", "Fraud flag"],
  PaymentRefunded: ["text-muted", "Refunded"],
};
const PROBLEMS = new Set<PaymentEvent["type"]>(["PaymentFailed", "FraudDetected"]);

function eventDetail(e: PaymentEvent) {
  if (e.data.failure_code) return humanize(e.data.failure_code);
  if (e.data.level) return `${humanize(e.data.level)} risk${e.data.score !== undefined ? `, score ${e.data.score}` : ""}`;
  if (e.type === "PaymentProcessed" && e.data.gateway) return `Through ${e.data.gateway}`;
  return "";
}

const th = "px-4 py-2 text-left font-medium text-muted";
const td = "px-4 py-2.5 whitespace-nowrap";

export function OverviewPage() {
  const overview = useOverview();
  const gateways = useGateways();
  const { events, state } = useEventStream();
  const [problemsOnly, setProblemsOnly] = useState(true);

  const o = overview.data;
  const gws = gateways.data?.data;
  const routable = (gws ?? []).filter((g) => g.routable).sort((a, b) => a.name.localeCompare(b.name));
  const shares = Object.fromEntries((o?.gateways ?? []).map((g) => [g.gateway, g.share]));
  const lead = o?.volume[0];
  const shown = (problemsOnly ? events.filter((e) => PROBLEMS.has(e.type)) : events).slice(0, 12);

  return (
    <div className="max-w-[1200px] space-y-7">
      <PageTitle title="Overview">
        <span className="text-muted">Last 24 hours{o && `, updated ${time(o.generated_at)}`}</span>
      </PageTitle>

      {overview.isError ? (
        <Panel>
          <ErrorNote error={overview.error} onRetry={() => overview.refetch()} />
        </Panel>
      ) : !o || !gws ? (
        <Loading />
      ) : (
        <>
          <AttentionList items={attentionItems(o, gws, state)} />

          <section aria-labelledby="figures-h">
            <h2 id="figures-h" className="mb-2 text-lg font-medium text-muted">
              Last 24 hours
            </h2>
            <div className="grid grid-cols-2 gap-x-8 border-t-2 border-ink lg:grid-cols-4">
              <Stat label="Payments" value={int(o.totals.payments)} note={`${int(o.totals.in_flight)} in flight`} />
              <Stat
                label="Success rate"
                value={pct(o.success_rate)}
                tone={o.success_rate >= TARGET_SUCCESS ? undefined : o.success_rate >= 0.75 ? "caution" : "stop"}
                note={`${int(o.totals.failed)} failed`}
              />
              <Stat label="Processing time, p95" value={ms(o.p95_processing_ms)} note={`Average ${ms(o.avg_processing_ms)}`} />
              <Stat
                label="Captured"
                value={lead ? money(lead.captured, lead.currency) : "None yet"}
                note={o.volume.length > 1 ? `Plus ${o.volume.length - 1} other currencies` : lead ? `${int(lead.count)} payments` : "No captures yet"}
              />
            </div>
          </section>
        </>
      )}

      <Panel
        title="Payments per hour"
        aside={
          <span className="flex gap-4">
            <span className="inline-flex items-center gap-1.5">
              <span aria-hidden="true" className="h-3 w-3 bg-go" />
              Captured
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span aria-hidden="true" className="h-3 w-3 bg-stop" />
              Failed
            </span>
          </span>
        }
      >
        <div className="h-[190px] px-2 py-3">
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
                <Bar dataKey="captured" name="Captured" stackId="a" fill="var(--go)" stroke="var(--panel)" strokeWidth={1} />
                <Bar dataKey="failed" name="Failed" stackId="a" fill="var(--stop)" stroke="var(--panel)" strokeWidth={1} />
              </BarChart>
            </ResponsiveContainer>
          )}
        </div>
      </Panel>

      <div className="grid items-start gap-6 xl:grid-cols-[minmax(0,1.2fr)_minmax(0,1fr)]">
        <Panel className="min-w-0" title="Gateways" aside={<Link to="/gateways" className="text-accent underline-offset-2 hover:underline">Routing yard and scores</Link>}>
          {gateways.isError ? (
            <ErrorNote error={gateways.error} onRetry={() => gateways.refetch()} />
          ) : !gws ? (
            <Loading />
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full text-[15px]">
                <thead className="border-b border-rule">
                  <tr>
                    <th scope="col" className={th}>Gateway</th>
                    <th scope="col" className={th}>State</th>
                    <th scope="col" className={th}>Share</th>
                    <th scope="col" className={`${th} text-right`}>Approved</th>
                    <th scope="col" className={`${th} text-right`}>p95</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-rule-soft">
                  {routable.map((g) => {
                    const [tone, label] = BREAKER[g.breaker.state];
                    const share = shares[g.name] ?? 0;
                    return (
                      <tr key={g.name}>
                        <th scope="row" className={`${td} text-left font-semibold`}>{g.name}</th>
                        <td className={td}>
                          <span className={`font-medium ${tone}`}>{label}</span>
                          {g.breaker.state === "OPEN" && g.breaker.opened_at && <span className="block text-sm text-muted">since {time(g.breaker.opened_at)}</span>}
                        </td>
                        <td className={td}>
                          <span className="flex items-center gap-2">
                            <span aria-hidden="true" className="h-1.5 w-14 bg-rule-soft">
                              <span className="block h-full bg-ink" style={{ width: pct(share, 0) }} />
                            </span>
                            {pct(share, 0)}
                          </span>
                        </td>
                        <td className={`${td} text-right`}>{pct(g.stats_24h.approval_rate)}</td>
                        <td className={`${td} text-right`}>{ms(g.stats_24h.p95_latency_ms)}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
        </Panel>

        <Panel className="min-w-0" title={o ? `Why ${int(o.totals.failed)} payments failed` : "Why payments failed"}>
          {!o ? (
            <Loading />
          ) : o.failure_codes.length === 0 ? (
            <Empty title="No failures">Every completed payment was captured.</Empty>
          ) : (
            <table className="w-full text-[15px]">
              <thead className="border-b border-rule">
                <tr>
                  <th scope="col" className={`${th} w-[46%]`}>Reason</th>
                  <th scope="col" className={th}>Payments</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-rule-soft">
                {o.failure_codes.slice(0, 7).map((f) => (
                  <tr key={f.code}>
                    <th scope="row" className={`${td} text-left font-normal`}>{humanize(f.code)}</th>
                    <td className={td}>
                      <span className="flex items-center gap-2.5">
                        <span aria-hidden="true" className="h-2 bg-stop" style={{ width: `${(f.count / o.failure_codes[0].count) * 70}%` }} />
                        {int(f.count)}
                      </span>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </Panel>
      </div>

      <Panel
        title="Latest events"
        aside={
          <span className="flex gap-2">
            <Chip active={problemsOnly} onClick={() => setProblemsOnly(true)}>
              Problems only
            </Chip>
            <Chip active={!problemsOnly} onClick={() => setProblemsOnly(false)}>
              All events
            </Chip>
          </span>
        }
      >
        {events.length === 0 ? (
          <Empty title="Waiting for payments">Events appear here as soon as Kafka delivers them.</Empty>
        ) : shown.length === 0 ? (
          <Empty title="No problems in the latest events">Failed payments and fraud flags appear here as they happen.</Empty>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full text-[15px]">
              <thead className="border-b border-rule">
                <tr>
                  <th scope="col" className={th}>Time</th>
                  <th scope="col" className={th}>Event</th>
                  <th scope="col" className={th}>Merchant</th>
                  <th scope="col" className={th}>Detail</th>
                  <th scope="col" className={`${th} text-right`}>Amount</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-rule-soft">
                {shown.map((e) => {
                  const [tone, label] = EVENT[e.type];
                  return (
                    <tr key={e.id}>
                      <td className={`${td} whitespace-nowrap text-muted`}>{time(e.occurred_at)}</td>
                      <td className={`${td} font-semibold ${tone}`}>{label}</td>
                      <td className={td}>{e.data.merchant_id ? merchantName(e.data.merchant_id) : e.data.payment_id.slice(0, 8)}</td>
                      <td className={`${td} text-muted`}>{eventDetail(e)}</td>
                      <td className={`${td} whitespace-nowrap text-right`}>
                        {e.data.amount !== undefined && e.data.currency ? money(e.data.amount, e.data.currency) : ""}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </Panel>
    </div>
  );
}
