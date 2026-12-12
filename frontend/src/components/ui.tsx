import { useEffect, useRef, type ReactNode } from "react";
import type { PaymentStatus, RiskLevel } from "../api/types";
import { ApiError } from "../api/client";

export type Signal = "go" | "caution" | "stop" | "idle";

const lampColor: Record<Signal, string> = {
  go: "bg-go",
  caution: "bg-caution",
  stop: "bg-stop",
  idle: "bg-track",
};
const textColor: Record<Signal, string> = {
  go: "text-go",
  caution: "text-caution",
  stop: "text-stop",
  idle: "text-muted",
};

/** A signal lamp with its label. State is never conveyed by colour alone. */
export function Lamp({ signal, label, pulse = false }: { signal: Signal; label: ReactNode; pulse?: boolean }) {
  return (
    <span className={`inline-flex items-center gap-2 font-medium ${textColor[signal]}`}>
      <span className="relative inline-flex h-2.5 w-2.5" aria-hidden="true">
        {pulse && (
          <span className={`absolute inline-flex h-full w-full rounded-full opacity-60 motion-safe:animate-ping ${lampColor[signal]}`} />
        )}
        <span className={`relative inline-flex h-2.5 w-2.5 rounded-full ${lampColor[signal]}`} />
      </span>
      {label}
    </span>
  );
}

const statusSignal: Record<PaymentStatus, Signal> = {
  SUCCESS: "go",
  PARTIALLY_REFUNDED: "go",
  REFUNDED: "idle",
  FAILED: "stop",
  PENDING: "caution",
  PROCESSING: "caution",
};
const statusLabel: Record<PaymentStatus, string> = {
  SUCCESS: "Captured",
  PARTIALLY_REFUNDED: "Partly refunded",
  REFUNDED: "Refunded",
  FAILED: "Failed",
  PENDING: "Pending",
  PROCESSING: "Processing",
};

export function StatusBadge({ status, failureCode }: { status: PaymentStatus; failureCode?: string }) {
  const label = status === "FAILED" && failureCode === "fraud_blocked" ? "Blocked" : statusLabel[status];
  return <Lamp signal={status === "FAILED" && failureCode === "fraud_blocked" ? "stop" : statusSignal[status]} label={label} />;
}

const riskSignal: Record<RiskLevel, Signal> = { LOW: "go", MEDIUM: "caution", HIGH: "stop" };
const riskLabel: Record<RiskLevel, string> = { LOW: "Low risk", MEDIUM: "Review", HIGH: "Blocked" };

export function RiskBadge({ level, score }: { level: RiskLevel; score?: number }) {
  return <Lamp signal={riskSignal[level]} label={score === undefined ? riskLabel[level] : `${riskLabel[level]} · ${score}`} />;
}

export function Panel({
  title,
  aside,
  children,
  className = "",
}: {
  title?: ReactNode;
  aside?: ReactNode;
  children: ReactNode;
  className?: string;
}) {
  return (
    <section className={`rounded border border-rule bg-panel ${className}`}>
      {(title || aside) && (
        <header className="flex items-center justify-between gap-4 border-b border-rule-soft px-4 py-2.5">
          <h2 className="text-[17px] font-medium">{title}</h2>
          {aside && <div className="text-sm text-muted">{aside}</div>}
        </header>
      )}
      {children}
    </section>
  );
}

/** The departure-board strip of headline figures. */
export function Board({ children }: { children: ReactNode }) {
  return (
    <div className="grid grid-cols-2 overflow-hidden rounded border border-rule bg-panel sm:grid-cols-3 xl:grid-cols-5 max-sm:[&>*:last-child:nth-child(odd)]:col-span-2 [&>*]:border-rule-soft [&>*]:border-b [&>*]:border-r">
      {children}
    </div>
  );
}

export function Figure({ label, value, note, tone }: { label: string; value: ReactNode; note?: ReactNode; tone?: Signal }) {
  return (
    <div className="min-w-0 px-4 py-3">
      <div className="text-sm text-muted">{label}</div>
      <div className={`truncate text-[28px] font-medium leading-tight sm:text-[32px] ${tone ? textColor[tone] : ""}`}>{value}</div>
      {note && <div className="text-sm text-muted">{note}</div>}
    </div>
  );
}

export function Loading({ label = "Loading" }: { label?: string }) {
  return <div className="px-4 py-8 text-center text-muted">{label}…</div>;
}

export function ErrorNote({ error, onRetry }: { error: unknown; onRetry?: () => void }) {
  const msg = error instanceof ApiError ? error.message : "The API could not be reached. Check that the backend is running.";
  return (
    <div role="alert" className="flex items-center justify-between gap-4 px-4 py-4 text-stop">
      <span>{msg}</span>
      {onRetry && (
        <button className="btn" onClick={onRetry}>
          Try again
        </button>
      )}
    </div>
  );
}

export function Empty({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="px-4 py-10 text-center">
      <div className="font-medium">{title}</div>
      {children && <div className="mt-1 text-muted">{children}</div>}
    </div>
  );
}

/** Right-hand drawer for details. Closes on Escape or the close button. */
export function Drawer({ open, onClose, title, children }: { open: boolean; onClose: () => void; title: ReactNode; children: ReactNode }) {
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", onKey);
    ref.current?.focus();
    return () => window.removeEventListener("keydown", onKey);
  }, [open, onClose]);
  if (!open) return null;
  return (
    <div className="fixed inset-0 z-40 flex justify-end bg-black/40" onClick={onClose}>
      <div
        ref={ref}
        tabIndex={-1}
        role="dialog"
        aria-modal="true"
        className="h-full w-full max-w-[640px] overflow-y-auto border-l border-rule bg-bg shadow-2xl outline-none"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="sticky top-0 z-10 flex items-center justify-between border-b border-rule bg-bg px-5 py-3">
          <div className="text-lg font-medium">{title}</div>
          <button className="btn" onClick={onClose} aria-label="Close details">
            Close
          </button>
        </div>
        <div className="space-y-4 p-5">{children}</div>
      </div>
    </div>
  );
}

export function Dialog({ open, onClose, title, children }: { open: boolean; onClose: () => void; title: string; children: ReactNode }) {
  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open, onClose]);
  if (!open) return null;
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4" onClick={onClose}>
      <div role="dialog" aria-modal="true" aria-label={title} className="w-full max-w-md rounded border border-rule bg-panel" onClick={(e) => e.stopPropagation()}>
        <div className="border-b border-rule-soft px-5 py-3 text-lg font-medium">{title}</div>
        <div className="p-5">{children}</div>
      </div>
    </div>
  );
}

/** Two-column facts list. */
export function Facts({ rows }: { rows: [string, ReactNode][] }) {
  return (
    <dl className="grid grid-cols-[minmax(120px,auto)_1fr] gap-x-6 gap-y-1.5 text-[15px]">
      {rows.map(([k, v]) => (
        <div key={k} className="contents">
          <dt className="text-muted">{k}</dt>
          <dd className="min-w-0 break-words">{v}</dd>
        </div>
      ))}
    </dl>
  );
}

export function Chip({ active, onClick, children }: { active: boolean; onClick: () => void; children: ReactNode }) {
  return (
    <button
      type="button"
      aria-pressed={active}
      onClick={onClick}
      className={`rounded border px-3 py-1 text-sm ${active ? "border-ink bg-raised" : "border-rule text-muted hover:text-ink"}`}
    >
      {children}
    </button>
  );
}
