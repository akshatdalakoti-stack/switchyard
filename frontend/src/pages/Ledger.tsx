import { useMemo, useState } from "react";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { api } from "../api/client";
import type { LedgerAccount, LedgerEntry, Page, Reconciliation } from "../api/types";
import { PageTitle } from "../components/Shell";
import { Seal } from "../components/Seal";
import { Empty, ErrorNote, Lamp, Loading, Panel } from "../components/ui";
import { dateTime, humanize, int, money, shortId, time } from "../lib/format";

const TYPE_ORDER: LedgerAccount["type"][] = ["ASSET", "EXPENSE", "LIABILITY", "REVENUE", "EQUITY"];

export function LedgerPage() {
  const recon = useQuery({ queryKey: ["reconciliation"], queryFn: () => api<Reconciliation>("/api/v1/ledger/reconciliation"), refetchInterval: 30_000 });
  const accounts = useQuery({ queryKey: ["accounts"], queryFn: () => api<{ data: LedgerAccount[] }>("/api/v1/ledger/accounts"), meta: { live: true } });
  const [account, setAccount] = useState("");
  const [kind, setKind] = useState("");
  const filter = useMemo(() => {
    const p = new URLSearchParams({ limit: "40" });
    if (account) p.set("account", account);
    if (kind) p.set("kind", kind);
    return p.toString();
  }, [account, kind]);
  const entries = useInfiniteQuery({
    queryKey: ["entries", filter],
    queryFn: ({ pageParam }) => api<Page<LedgerEntry>>(`/api/v1/ledger/entries?${filter}${pageParam ? `&cursor=${pageParam}` : ""}`),
    initialPageParam: "",
    getNextPageParam: (l) => (l.pagination.has_more ? l.pagination.next_cursor : undefined),
    meta: { live: true },
  });

  const byCurrency = useMemo(() => {
    const m = new Map<string, LedgerAccount[]>();
    for (const a of accounts.data?.data ?? []) m.set(a.currency, [...(m.get(a.currency) ?? []), a]);
    for (const list of m.values()) list.sort((a, b) => TYPE_ORDER.indexOf(a.type) - TYPE_ORDER.indexOf(b.type) || a.code.localeCompare(b.code));
    return [...m.entries()].sort((a, b) => b[1].length - a[1].length);
  }, [accounts.data]);
  const codes = [...new Set((accounts.data?.data ?? []).map((a) => a.code))].sort();
  const r = recon.data;
  const failed = r?.checks.filter((c) => !c.ok).length ?? 0;

  return (
    <>
      <PageTitle title="Ledger">
        <span className="text-muted">Double-entry · every journal balances, enforced by the database</span>
      </PageTitle>

      <div className="grid gap-4 xl:grid-cols-[360px_minmax(0,1fr)]">
        <Panel title="Reconciliation" aside={r ? `checked ${time(r.checked_at)}` : undefined}>
          {recon.isError ? (
            <ErrorNote error={recon.error} onRetry={() => recon.refetch()} />
          ) : !r ? (
            <Loading label="Reconciling" />
          ) : (
            <div className="flex flex-col items-center gap-3 p-4">
              <Seal ok={r.ok} checks={r.checks.length} failed={failed} />
              <div className="text-center">
                <div className="text-lg font-medium">{r.ok ? "Books balance" : "Books out of balance"}</div>
                <p className="text-muted">
                  {int(r.journals)} journals, {int(r.entries)} entries, {int(r.accounts)} accounts checked in {r.duration_ms.toFixed(0)} ms.
                </p>
              </div>
              <ul className="w-full space-y-1.5 text-[15px]">
                {r.checks.map((c) => (
                  <li key={c.name} title={c.description}>
                    <Lamp signal={c.ok ? "go" : "stop"} label={<span className={c.ok ? "text-ink" : ""}>{humanize(c.name)}</span>} />
                    {!c.ok && (
                      <div className="ml-5 text-sm text-stop">
                        {c.violations} violation{c.violations === 1 ? "" : "s"}
                        {c.samples?.[0] ? `: ${c.samples[0]}` : ""}
                      </div>
                    )}
                  </li>
                ))}
              </ul>
              <button className="btn" onClick={() => recon.refetch()} disabled={recon.isFetching}>
                {recon.isFetching ? "Reconciling…" : "Reconcile now"}
              </button>
            </div>
          )}
        </Panel>

        <Panel title="Account balances" aside="Shown in each account's normal direction">
          {accounts.isError ? (
            <ErrorNote error={accounts.error} />
          ) : !accounts.data ? (
            <Loading />
          ) : byCurrency.length === 0 ? (
            <Empty title="Nothing booked yet">Accounts appear when the first payment is captured.</Empty>
          ) : (
            <div className="grid gap-x-8 gap-y-4 p-4 md:grid-cols-2">
              {byCurrency.map(([currency, list]) => {
                const net = list.reduce((s, a) => s + a.net, 0);
                return (
                  <div key={currency}>
                    <div className="mb-1 flex items-baseline justify-between border-b border-rule-soft pb-1">
                      <span className="font-medium">{currency}</span>
                      <span className={`text-sm ${net === 0 ? "text-go" : "text-stop"}`}>{net === 0 ? "nets to zero" : `off by ${money(net, currency)}`}</span>
                    </div>
                    <table className="w-full text-[15px]">
                      <tbody>
                        {list.map((a) => (
                          <tr key={a.code}>
                            <td className="w-[4.75rem] py-0.5 pr-2 align-top text-sm leading-6 text-muted">{a.type.toLowerCase()}</td>
                            <td className="py-0.5 pr-3 align-top break-words">
                              <button className="text-left hover:underline" onClick={() => setAccount(a.code)}>
                                {a.code.split(":").map((part, i) => (
                                  <span key={i}>
                                    {i > 0 && (
                                      <>
                                        :<wbr />
                                      </>
                                    )}
                                    {part}
                                  </span>
                                ))}
                              </button>
                            </td>
                            <td className="py-0.5 text-right align-top whitespace-nowrap tabular-nums">{money(a.balance, currency)}</td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                );
              })}
            </div>
          )}
        </Panel>
      </div>

      <Panel
        className="mt-4"
        title="Entries"
        aside={
          <div className="flex flex-wrap gap-2">
            <select className="field" value={account} onChange={(e) => setAccount(e.target.value)} aria-label="Account">
              <option value="">All accounts</option>
              {codes.map((c) => (
                <option key={c}>{c}</option>
              ))}
            </select>
            <select className="field" value={kind} onChange={(e) => setKind(e.target.value)} aria-label="Journal kind">
              <option value="">Captures and refunds</option>
              <option value="PAYMENT_CAPTURE">Captures</option>
              <option value="REFUND">Refunds</option>
            </select>
          </div>
        }
      >
        {entries.isError ? (
          <ErrorNote error={entries.error} />
        ) : !entries.data ? (
          <Loading />
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full min-w-[720px] text-left text-[15px]">
              <thead className="text-sm text-muted">
                <tr className="border-b border-rule-soft">
                  <th className="px-4 py-2 font-normal">Posted</th>
                  <th className="px-4 py-2 font-normal">Journal</th>
                  <th className="px-4 py-2 font-normal">Account</th>
                  <th className="px-4 py-2 text-right font-normal">Debit</th>
                  <th className="px-4 py-2 text-right font-normal">Credit</th>
                  <th className="px-4 py-2 font-normal">Payment</th>
                </tr>
              </thead>
              <tbody>
                {entries.data.pages
                  .flatMap((p) => p.data)
                  .map((e) => (
                    <tr key={e.id} className="border-b border-rule-soft">
                      <td className="px-4 py-1.5 text-muted">{dateTime(e.created_at)}</td>
                      <td className="px-4 py-1.5">{e.journal_kind === "REFUND" ? "Refund" : "Capture"}</td>
                      <td className="px-4 py-1.5">{e.account_code}</td>
                      <td className="px-4 py-1.5 text-right">{e.direction === "DEBIT" ? money(e.amount, e.currency) : ""}</td>
                      <td className="px-4 py-1.5 text-right">{e.direction === "CREDIT" ? money(e.amount, e.currency) : ""}</td>
                      <td className="px-4 py-1.5">
                        <Link className="text-muted hover:underline" to={`/transactions?payment=${e.payment_id}`}>
                          {shortId(e.payment_id)}
                        </Link>
                      </td>
                    </tr>
                  ))}
              </tbody>
            </table>
            {entries.hasNextPage && (
              <div className="px-4 py-3 text-center">
                <button className="btn" onClick={() => entries.fetchNextPage()} disabled={entries.isFetchingNextPage}>
                  {entries.isFetchingNextPage ? "Loading…" : "Load more"}
                </button>
              </div>
            )}
          </div>
        )}
      </Panel>
    </>
  );
}
