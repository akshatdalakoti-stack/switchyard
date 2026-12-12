/**
 * The reconciliation seal. Double-entry bookkeeping is equivalent exchange:
 * every debit is matched by an equal credit. The seal (circle, square,
 * triangle, circle; alchemy's figure for the philosopher's stone) is drawn
 * whole only when every reconciliation check passes. When a check fails, its
 * share of the outer ring is broken and marked, so the drawing itself says
 * how much of the books is out of balance.
 */
export function Seal({ ok, checks, failed, size = 220 }: { ok: boolean; checks: number; failed: number; size?: number }) {
  const r = 104;
  const circumference = 2 * Math.PI * r;
  const broken = checks > 0 ? (failed / checks) * circumference : 0;
  const stroke = ok ? "var(--brass)" : "var(--stop)";
  return (
    <svg width={size} height={size} viewBox="-120 -120 240 240" role="img" aria-label={ok ? "Books balance" : `${failed} of ${checks} reconciliation checks failing`}>
      <title>{ok ? "Books balance" : "Books out of balance"}</title>
      <circle r={r} fill="none" stroke="var(--rule)" strokeWidth="2" />
      <circle
        r={r}
        fill="none"
        stroke={stroke}
        strokeWidth="2.5"
        strokeDasharray={`${circumference - broken} ${circumference}`}
        transform="rotate(-90)"
        style={{ transition: "stroke-dasharray 600ms ease" }}
      />
      <circle r="92" fill="none" stroke={stroke} strokeOpacity="0.5" strokeDasharray="3 6" />
      <rect x="-64" y="-64" width="128" height="128" fill="none" stroke={stroke} strokeWidth="1.6" />
      <path d="M0-64 55.4 32-55.4 32Z" fill="none" stroke="var(--ink)" strokeOpacity="0.55" strokeWidth="1.4" />
      <circle r="32" fill="none" stroke={ok ? "var(--go)" : "var(--stop)"} strokeWidth="1.8" />
      <text y="6" textAnchor="middle" fontSize="17" fontWeight="600" fill={ok ? "var(--go)" : "var(--stop)"}>
        {ok ? "0.00" : `${failed}✕`}
      </text>
      <text y="-110" textAnchor="middle" fontSize="11" fill="var(--muted)">
        debits
      </text>
      <text y="118" textAnchor="middle" fontSize="11" fill="var(--muted)">
        credits
      </text>
    </svg>
  );
}

export function SealMark({ size = 22 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="-12 -12 24 24" fill="none" stroke="var(--brass)" strokeWidth="1.4" aria-hidden="true">
      <circle r="10.5" />
      <rect x="-6.5" y="-6.5" width="13" height="13" />
      <path d="M0-6.5 5.6 3.25-5.6 3.25Z" />
      <circle r="3.25" />
    </svg>
  );
}
