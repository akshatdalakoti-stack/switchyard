import { useMemo, useState } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useSearchParams } from "react-router-dom";
import { api, ApiError, newIdempotencyKey } from "../api/client";
import type { Instrument, LedgerEntry, Page, Payment, PaymentDetail, PaymentStatus } from "../api/types";
import { useAuth } from "../auth/AuthContext";
import { PageTitle } from "../components/Shell";
import { Chip, Dialog, Drawer, Empty, ErrorNote, Facts, Lamp, Loading, Panel, RiskBadge, StatusBadge } from "../components/ui";
import { CURRENCIES, dateTime, humanize, merchantName, MERCHANT_IDS, money, shortId, time, toMinor } from "../lib/format";

const STATUSES: PaymentStatus[] = ["SUCCESS", "FAILED", "PARTIALLY_REFUNDED", "REFUNDED", "PROCESSING", "PENDING"];
const STATUS_LABEL: Record<PaymentStatus, string> = {
  SUCCESS: "Captured",
  FAILED: "Failed",
  PARTIALLY_REFUNDED: "Partly refunded",
  REFUNDED: "Refunded",
  PROCESSING: "Processing",
  PENDING: "Pending",
};

export function TransactionsPage() {
  const { can } = useAuth();
  const [params, setParams] = useSearchParams();
  const [q, setQ] = useState(params.get("q") ?? "");
  // A link can open the list already filtered, e.g. ?status=FAILED from the overview.
  const [statuses, setStatuses] = useState<PaymentStatus[]>(() =>
    (params.get("status") ?? "").split(",").filter((s): s is PaymentStatus => (STATUSES as string[]).includes(s)),
  );
  const [merchant, setMerchant] = useState("");
  const [currency, setCurrency] = useState("");
  const [creating, setCreating] = useState(false);
  const selected = params.get("payment");

  const filter = useMemo(() => {
    const p = new URLSearchParams({ limit: "25" });
    if (q.trim()) p.set("q", q.trim());
    if (statuses.length) p.set("status", statuses.join(","));
    if (merchant) p.set("merchant_id", merchant);
    if (currency) p.set("currency", currency);
    return p.toString();
  }, [q, statuses, merchant, currency]);

  const list = useInfiniteQuery({
    queryKey: ["payments", filter],
    queryFn: ({ pageParam }) => api<Page<Payment>>(`/api/v1/payments?${filter}${pageParam ? `&cursor=${pageParam}` : ""}`),
    initialPageParam: "",
    getNextPageParam: (last) => (last.pagination.has_more ? last.pagination.next_cursor : undefined),
    meta: { live: true },
  });
  const rows = list.data?.pages.flatMap((p) => p.data) ?? [];

  const open = (id: string | null) => {
    const next = new URLSearchParams(params);
    if (id) next.set("payment", id);
    else next.delete("payment");
    setParams(next, { replace: true });
  };
  const toggleStatus = (s: PaymentStatus) => setStatuses((cur) => (cur.includes(s) ? cur.filter((x) => x !== s) : [...cur, s]));

  return (
    <>
      <PageTitle title="Transactions">
        {can("payments:write") && (
          <button className="btn btn-primary" onClick={() => setCreating(true)}>
            New test payment
          </button>
        )}
      </PageTitle>

      <Panel>
        <div className="flex flex-wrap items-center gap-2 border-b border-rule-soft px-4 py-3">
          <input
            className="field w-full sm:w-72"
            placeholder="Payment ID, customer, or description"
            value={q}
            onChange={(e) => setQ(e.target.value)}
            aria-label="Search payments"
          />
          <select className="field" value={merchant} onChange={(e) => setMerchant(e.target.value)} aria-label="Merchant">
            <option value="">All merchants</option>
            {MERCHANT_IDS.map((m) => (
              <option key={m} value={m}>
                {merchantName(m)}
              </option>
            ))}
          </select>
          <select className="field" value={currency} onChange={(e) => setCurrency(e.target.value)} aria-label="Currency">
            <option value="">All currencies</option>
            {CURRENCIES.map((c) => (
              <option key={c}>{c}</option>
            ))}
          </select>
          <div className="flex flex-wrap gap-1.5" role="group" aria-label="Status">
            {STATUSES.map((s) => (
              <Chip key={s} active={statuses.includes(s)} onClick={() => toggleStatus(s)}>
                {STATUS_LABEL[s]}
              </Chip>
            ))}
          </div>
        </div>

        {list.isError ? (
          <ErrorNote error={list.error} onRetry={() => list.refetch()} />
        ) : list.isPending ? (
          <Loading />
        ) : rows.length === 0 ? (
          <Empty title="No payments match these filters">Clear a filter, or create a test payment.</Empty>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full text-left text-[15px] md:min-w-[760px]">
              <thead className="text-sm text-muted">
                <tr className="border-b border-rule-soft">
                  <th className="px-4 py-2 font-normal max-sm:hidden">Created</th>
                  <th className="px-4 py-2 text-right font-normal">Amount</th>
                  <th className="px-4 py-2 font-normal">Merchant</th>
                  <th className="px-4 py-2 font-normal max-md:hidden">Customer</th>
                  <th className="px-4 py-2 font-normal">Status</th>
                  <th className="px-4 py-2 font-normal max-md:hidden">Gateway</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((p) => (
                  <tr
                    key={p.id}
                    tabIndex={0}
                    onClick={() => open(p.id)}
                    onKeyDown={(e) => e.key === "Enter" && open(p.id)}
                    className="cursor-pointer border-b border-rule-soft hover:bg-raised"
                  >
                    <td className="px-4 py-2 text-muted max-sm:hidden">{dateTime(p.created_at)}</td>
                    <td className="px-4 py-2 text-right font-medium">{money(p.amount, p.currency)}</td>
                    <td className="px-4 py-2">{merchantName(p.merchant_id)}</td>
                    <td className="px-4 py-2 text-muted max-md:hidden">{p.customer_id}</td>
                    <td className="px-4 py-2">
                      <StatusBadge status={p.status} failureCode={p.failure_code} />
                    </td>
                    <td className="px-4 py-2 text-muted max-md:hidden">{p.gateway ?? "—"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
            {list.hasNextPage && (
              <div className="px-4 py-3 text-center">
                <button className="btn" onClick={() => list.fetchNextPage()} disabled={list.isFetchingNextPage}>
                  {list.isFetchingNextPage ? "Loading…" : "Load more"}
                </button>
              </div>
            )}
          </div>
        )}
      </Panel>

      <Drawer open={Boolean(selected)} onClose={() => open(null)} title={selected ? `Payment ${shortId(selected)}` : ""}>
        {selected && <PaymentDetailView id={selected} />}
      </Drawer>
      {/* Mounted per opening, so every opening starts clean with a fresh idempotency key. */}
      {creating && <NewPaymentDialog onClose={() => setCreating(false)} onCreated={(id) => open(id)} />}
    </>
  );
}

function PaymentDetailView({ id }: { id: string }) {
  const { can } = useAuth();
  const detail = useQuery({ queryKey: ["payment", id], queryFn: () => api<PaymentDetail>(`/api/v1/payments/${id}`), meta: { live: true } });
  const ledger = useQuery({
    queryKey: ["payment-ledger", id],
    queryFn: () => api<Page<LedgerEntry>>(`/api/v1/ledger/entries?payment_id=${id}&limit=50`),
    enabled: can("ledger:read"),
  });

  if (detail.isError) return <ErrorNote error={detail.error} onRetry={() => detail.refetch()} />;
  if (!detail.data) return <Loading />;
  const p = detail.data;
  const refundable = (p.status === "SUCCESS" || p.status === "PARTIALLY_REFUNDED") && can("refunds:write");

  return (
    <>
      <div className="flex flex-wrap items-baseline justify-between gap-3">
        <div className="text-[34px] font-medium leading-none">{money(p.amount, p.currency)}</div>
        <StatusBadge status={p.status} failureCode={p.failure_code} />
      </div>
      {p.failure_message && <p className="text-stop">{p.failure_message}</p>}

      <Panel title="Details">
        <div className="p-4">
          <Facts
            rows={[
              ["Payment ID", <code key="id" className="text-sm">{p.id}</code>],
              ["Merchant", merchantName(p.merchant_id)],
              ["Customer", p.customer_id],
              ["Method", methodLabel(p.payment_method)],
              ["Description", p.description || "—"],
              ["Gateway", p.gateway ? `${p.gateway}${p.gateway_reference ? ` · ${p.gateway_reference}` : ""}` : "—"],
              ["Fees", p.processed_at && p.status !== "FAILED" ? `gateway ${money(p.gateway_fee, p.currency)} · platform ${money(p.platform_fee, p.currency)}` : "—"],
              ["Refunded", money(p.refunded_amount, p.currency)],
              ["Created", dateTime(p.created_at)],
            ]}
          />
        </div>
      </Panel>

      <Panel title="Timeline">
        <ol className="space-y-1.5 p-4 text-[15px]">
          {p.status_history.map((h, i) => (
            <li key={i} className="grid grid-cols-[76px_150px_1fr] gap-3">
              <span className="text-muted">{time(h.created_at)}</span>
              <span>{STATUS_LABEL[h.to]}</span>
              <span className="text-muted">{h.reason}</span>
            </li>
          ))}
        </ol>
      </Panel>

      <Panel title="Route" aside={p.attempts.length > 1 ? "Failed over" : undefined}>
        {p.attempts.length === 0 ? (
          <Empty title="No gateway was called">{p.failure_code === "fraud_blocked" ? "Blocked by fraud screening before routing." : "Recorded before routing existed."}</Empty>
        ) : (
          <ol className="space-y-1.5 p-4 text-[15px]">
            {p.attempts.map((a, i) => (
              <li key={i} className="grid grid-cols-[110px_120px_70px_1fr] items-baseline gap-3">
                <span className="font-medium">{a.gateway}</span>
                <Lamp signal={a.outcome === "approved" ? "go" : a.outcome === "declined" ? "caution" : "stop"} label={humanize(a.outcome)} />
                <span className="text-muted">{a.latency_ms} ms</span>
                <span className="truncate text-muted">{a.error ? humanize(a.error) : ""}</span>
              </li>
            ))}
          </ol>
        )}
      </Panel>

      <Panel title="Fraud screening">
        {!p.fraud ? (
          <Empty title="Not screened">This payment predates fraud screening.</Empty>
        ) : (
          <div className="space-y-2 p-4">
            <RiskBadge level={p.fraud.level} score={p.fraud.score} />
            {p.fraud.signals.length === 0 ? (
              <p className="text-muted">No rule fired.</p>
            ) : (
              <ul className="space-y-1 text-[15px]">
                {p.fraud.signals.map((s) => (
                  <li key={s.rule} className="grid grid-cols-[44px_1fr] gap-2">
                    <span className="text-caution">+{s.points}</span>
                    <span>{s.reason}</span>
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
      </Panel>

      <Panel title="Refunds">
        <div className="space-y-3 p-4">
          {p.refunds.length === 0 && <p className="text-muted">No refunds.</p>}
          {p.refunds.map((r) => (
            <div key={r.id} className="grid grid-cols-[110px_120px_1fr] gap-3 text-[15px]">
              <span className="font-medium">{money(r.amount, r.currency)}</span>
              <Lamp signal={r.status === "SUCCEEDED" ? "go" : r.status === "FAILED" ? "stop" : "caution"} label={humanize(r.status)} />
              <span className="truncate text-muted">{r.reason || r.failure_code || ""}</span>
            </div>
          ))}
          {refundable && <RefundForm payment={p} />}
        </div>
      </Panel>

      {can("ledger:read") && (
        <Panel title="Ledger entries">
          {!ledger.data ? (
            <Loading />
          ) : ledger.data.data.length === 0 ? (
            <Empty title="Nothing booked">Only captured payments and refunds are booked.</Empty>
          ) : (
            <table className="w-full text-[15px]">
              <thead className="text-sm text-muted">
                <tr className="border-b border-rule-soft">
                  <th className="px-4 py-1.5 text-left font-normal" scope="col">Journal</th>
                  <th className="px-4 py-1.5 text-left font-normal" scope="col">Account</th>
                  <th className="px-4 py-1.5 text-right font-normal" scope="col">Debit</th>
                  <th className="px-4 py-1.5 text-right font-normal" scope="col">Credit</th>
                </tr>
              </thead>
              <tbody>
                {[...ledger.data.data].reverse().map((e) => (
                  <tr key={e.id} className="border-b border-rule-soft">
                    <td className="px-4 py-1.5 text-muted">{e.journal_kind === "REFUND" ? "Refund" : "Capture"}</td>
                    <td className="px-4 py-1.5">{e.account_code}</td>
                    <td className="px-4 py-1.5 text-right">{e.direction === "DEBIT" ? money(e.amount, e.currency) : ""}</td>
                    <td className="px-4 py-1.5 text-right">{e.direction === "CREDIT" ? money(e.amount, e.currency) : ""}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </Panel>
      )}
    </>
  );
}

function RefundForm({ payment }: { payment: PaymentDetail }) {
  const qc = useQueryClient();
  const remaining = payment.amount - payment.refunded_amount;
  const [amount, setAmount] = useState("");
  const [reason, setReason] = useState("");
  // One key per refund attempt: a retry after a network error reuses it, so
  // the refund cannot happen twice.
  const [key, setKey] = useState(newIdempotencyKey);
  const [error, setError] = useState("");

  const refund = useMutation({
    mutationFn: (minor: number | null) =>
      api(`/api/v1/payments/${payment.id}/refund`, {
        method: "POST",
        idempotencyKey: key,
        body: { ...(minor ? { amount: minor } : {}), ...(reason ? { reason } : {}) },
      }),
    onSuccess: () => {
      setAmount("");
      setReason("");
      setKey(newIdempotencyKey());
      qc.invalidateQueries();
    },
    onError: (e) => setError(e instanceof ApiError ? (e.details[0]?.issue ?? e.message) : "The refund request did not reach the API. Try again."),
  });

  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    setError("");
    let minor: number | null = null;
    if (amount.trim()) {
      minor = toMinor(amount, payment.currency);
      if (!minor || minor <= 0) return setError(`Enter an amount like 12.50, or leave it empty to refund ${money(remaining, payment.currency)}.`);
      if (minor > remaining) return setError(`At most ${money(remaining, payment.currency)} can be refunded.`);
    }
    refund.mutate(minor);
  };

  return (
    <form onSubmit={submit} className="space-y-2 border-t border-rule-soft pt-3">
      <div className="flex flex-wrap gap-2">
        <input
          className="field w-36"
          inputMode="decimal"
          placeholder={money(remaining, payment.currency)}
          value={amount}
          onChange={(e) => setAmount(e.target.value)}
          aria-label={`Refund amount in ${payment.currency}`}
        />
        <input className="field min-w-0 flex-1" placeholder="Reason (optional)" value={reason} onChange={(e) => setReason(e.target.value)} aria-label="Reason" />
        <button className="btn btn-primary" disabled={refund.isPending}>
          {refund.isPending ? "Refunding…" : amount ? "Refund amount" : "Refund remainder"}
        </button>
      </div>
      {error && (
        <p role="alert" className="text-sm text-stop">
          {error}
        </p>
      )}
    </form>
  );
}

function NewPaymentDialog({ onClose, onCreated }: { onClose: () => void; onCreated: (id: string) => void }) {
  const qc = useQueryClient();
  const methods = useQuery({ queryKey: ["payment-methods"], queryFn: () => api<{ data: Instrument[] }>("/api/v1/payment-methods") });
  const [form, setForm] = useState({ merchant: "mch_acme_store", customer: "cus_demo_1", amount: "25.99", currency: "USD", token: "tok_visa_success" });
  // One key per dialog: retrying after a network error cannot double-charge.
  const [key] = useState(newIdempotencyKey);
  const [error, setError] = useState("");

  const instrument = methods.data?.data.find((m) => m.token === form.token);
  const create = useMutation({
    mutationFn: () => {
      const minor = toMinor(form.amount, form.currency);
      if (!minor) throw new ApiError(0, "INPUT", `Enter an amount like ${form.currency === "JPY" ? "500" : "25.99"}.`);
      return api<Payment>("/api/v1/payments", {
        method: "POST",
        idempotencyKey: key,
        body: {
          merchant_id: form.merchant,
          customer_id: form.customer,
          amount: minor,
          currency: form.currency,
          payment_method: { type: instrument?.type ?? "CARD", token: form.token },
          description: "Created from the dashboard",
        },
      });
    },
    onSuccess: (p) => {
      qc.invalidateQueries();
      onClose();
      onCreated(p.id);
    },
    onError: (e) => setError(e instanceof ApiError ? (e.details.map((d) => `${d.field}: ${d.issue}`).join(" ") || e.message) : "The API could not be reached."),
  });
  const set = (k: keyof typeof form) => (e: React.ChangeEvent<HTMLInputElement | HTMLSelectElement>) => setForm({ ...form, [k]: e.target.value });

  return (
    <Dialog open onClose={onClose} title="New test payment">
      <form
        className="space-y-3"
        onSubmit={(e) => {
          e.preventDefault();
          setError("");
          create.mutate();
        }}
      >
        <label className="block">
          <span className="text-sm text-muted">Merchant</span>
          <select className="field mt-1 w-full" value={form.merchant} onChange={set("merchant")}>
            {MERCHANT_IDS.map((m) => (
              <option key={m} value={m}>
                {merchantName(m)}
              </option>
            ))}
          </select>
        </label>
        <label className="block">
          <span className="text-sm text-muted">Customer ID</span>
          <input className="field mt-1 w-full" value={form.customer} onChange={set("customer")} />
        </label>
        <div className="grid grid-cols-[1fr_110px] gap-2">
          <label className="block">
            <span className="text-sm text-muted">Amount</span>
            <input className="field mt-1 w-full" inputMode="decimal" value={form.amount} onChange={set("amount")} />
          </label>
          <label className="block">
            <span className="text-sm text-muted">Currency</span>
            <select className="field mt-1 w-full" value={form.currency} onChange={set("currency")}>
              {CURRENCIES.map((c) => (
                <option key={c}>{c}</option>
              ))}
            </select>
          </label>
        </div>
        <label className="block">
          <span className="text-sm text-muted">Simulated payment method</span>
          <select className="field mt-1 w-full" value={form.token} onChange={set("token")}>
            {(methods.data?.data ?? []).map((m) => (
              <option key={m.token} value={m.token}>
                {m.description}
              </option>
            ))}
          </select>
        </label>
        {error && (
          <p role="alert" className="text-sm text-stop">
            {error}
          </p>
        )}
        <div className="flex justify-end gap-2 pt-1">
          <button type="button" className="btn" onClick={onClose}>
            Cancel
          </button>
          <button className="btn btn-primary" disabled={create.isPending}>
            {create.isPending ? "Charging…" : "Charge payment"}
          </button>
        </div>
      </form>
    </Dialog>
  );
}

/** "card · visa", or just "upi" when the brand only repeats the type. */
function methodLabel(m: { type: string; brand?: string; token: string }) {
  const type = m.type.toLowerCase().replace("_", " ");
  const detail = m.brand ?? m.token;
  return detail.toLowerCase() === type ? type : `${type} · ${detail}`;
}
