import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { Bar, BarChart, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { api } from "../api/client";
import type { FraudAlert, Overview, Page } from "../api/types";
import { PageTitle } from "../components/Shell";
import { Board, Chip, Empty, ErrorNote, Figure, Loading, Panel, RiskBadge } from "../components/ui";
import { ago, humanize, int, merchantName, money } from "../lib/format";

type Level = "MEDIUM" | "HIGH";

export function FraudPage() {
  const [levels, setLevels] = useState<Level[]>([]);
  const query = levels.length ? `&level=${levels.join(",")}` : "";
  const alerts = useQuery({
    queryKey: ["fraud-alerts", query],
    queryFn: () => api<Page<FraudAlert>>(`/api/v1/fraud/alerts?limit=100${query}`),
    refetchInterval: 15_000,
    meta: { live: true },
  });
  const overview = useQuery({ queryKey: ["overview"], queryFn: () => api<Overview>("/api/v1/analytics/overview?hours=24"), meta: { live: true } });
  const [open, setOpen] = useState<string | null>(null);

  const data = alerts.data?.data ?? [];
  const ruleCounts = Object.entries(
    data.flatMap((a) => a.signals.map((s) => s.rule)).reduce<Record<string, number>>((m, r) => ({ ...m, [r]: (m[r] ?? 0) + 1 }), {}),
  )
    .map(([rule, count]) => ({ rule: humanize(rule), count }))
    .sort((a, b) => b.count - a.count);
  const toggle = (l: Level) => setLevels((cur) => (cur.includes(l) ? cur.filter((x) => x !== l) : [...cur, l]));
  const o = overview.data;

  return (
    <>
      <PageTitle title="Fraud monitoring">
        <span className="text-muted">Scored before every charge · rules {data[0]?.rules_version ?? "v1"}</span>
      </PageTitle>
      {o && (
        <Board>
          <Figure label="Alerts (24h)" value={int(o.fraud.alerts)} tone={o.fraud.alerts ? "caution" : undefined} />
          <Figure label="Blocked before charging" value={int(o.fraud.blocked)} tone={o.fraud.blocked ? "stop" : undefined} />
          <Figure label="Sent for review" value={int(o.fraud.alerts - o.fraud.blocked)} />
          <Figure label="Screened payments" value={int(o.totals.payments)} />
          <Figure label="Alert rate" value={o.totals.payments ? `${((o.fraud.alerts / o.totals.payments) * 100).toFixed(1)}%` : "—"} />
        </Board>
      )}

      <div className="mt-4 grid gap-4 xl:grid-cols-[minmax(0,1.5fr)_minmax(0,1fr)]">
        <Panel
          title="Alerts"
          aside={
            <div className="flex gap-1.5" role="group" aria-label="Risk level">
              <Chip active={levels.includes("HIGH")} onClick={() => toggle("HIGH")}>
                Blocked
              </Chip>
              <Chip active={levels.includes("MEDIUM")} onClick={() => toggle("MEDIUM")}>
                Review
              </Chip>
            </div>
          }
        >
          {alerts.isError ? (
            <ErrorNote error={alerts.error} onRetry={() => alerts.refetch()} />
          ) : !alerts.data ? (
            <Loading />
          ) : data.length === 0 ? (
            <Empty title="No alerts">Payments scored medium or high risk will appear here with the reasons.</Empty>
          ) : (
            <ul className="divide-y divide-rule-soft">
              {data.map((a) => {
                const expanded = open === a.payment_id;
                return (
                  <li key={a.payment_id}>
                    <button
                      className="grid w-full grid-cols-[150px_1fr_auto] items-baseline gap-3 px-4 py-2 text-left hover:bg-raised"
                      aria-expanded={expanded}
                      onClick={() => setOpen(expanded ? null : a.payment_id)}
                    >
                      <RiskBadge level={a.level} score={a.score} />
                      <span className="truncate">
                        {money(a.amount, a.currency)} <span className="text-muted">· {a.customer_id} · {merchantName(a.merchant_id)}</span>
                      </span>
                      <span className="text-sm text-muted">{ago(a.created_at)}</span>
                    </button>
                    {expanded && (
                      <div className="px-4 pb-3">
                        <ul className="space-y-1 text-[15px]">
                          {a.signals.map((s) => (
                            <li key={s.rule} className="grid grid-cols-[44px_1fr] gap-2">
                              <span className="text-caution">+{s.points}</span>
                              <span>{s.reason}</span>
                            </li>
                          ))}
                        </ul>
                        <Link className="mt-2 inline-block text-sm underline" to={`/transactions?payment=${a.payment_id}`}>
                          Open payment
                        </Link>
                      </div>
                    )}
                  </li>
                );
              })}
            </ul>
          )}
        </Panel>

        <Panel title="Rules behind these alerts" aside={`${data.length} alerts`}>
          <div className="h-[320px] px-2 py-3">
            {ruleCounts.length === 0 ? (
              <Empty title="No rules fired yet" />
            ) : (
              <ResponsiveContainer width="100%" height="100%">
                <BarChart data={ruleCounts} layout="vertical" margin={{ left: 8, right: 24 }}>
                  <XAxis type="number" allowDecimals={false} tick={{ fill: "var(--muted)", fontSize: 12 }} axisLine={{ stroke: "var(--rule)" }} tickLine={false} />
                  <YAxis type="category" dataKey="rule" width={170} tick={{ fill: "var(--ink)", fontSize: 13 }} axisLine={false} tickLine={false} />
                  <Tooltip
                    cursor={{ fill: "var(--rule-soft)" }}
                    contentStyle={{ background: "var(--panel)", border: "1px solid var(--rule)", borderRadius: 4, color: "var(--ink)" }}
                    formatter={(v) => [v, "Alerts"]}
                  />
                  <Bar dataKey="count" fill="var(--s1)" radius={[0, 3, 3, 0]} barSize={14} label={{ position: "right", fill: "var(--muted)", fontSize: 12 }} />
                </BarChart>
              </ResponsiveContainer>
            )}
          </div>
        </Panel>
      </div>
    </>
  );
}
