// Formatting helpers. Amounts arrive as integers in minor units; the exponent
// per currency mirrors the backend's payment.Currencies table.

const EXPONENT: Record<string, number> = { USD: 2, EUR: 2, GBP: 2, INR: 2, SGD: 2, JPY: 0 };

export function exponent(currency: string) {
  return EXPONENT[currency] ?? 2;
}

const moneyFormatters = new Map<string, Intl.NumberFormat>();

export function money(minor: number, currency: string) {
  let f = moneyFormatters.get(currency);
  if (!f) {
    const e = exponent(currency);
    f = new Intl.NumberFormat(undefined, {
      style: "currency",
      currency,
      minimumFractionDigits: e,
      maximumFractionDigits: e,
    });
    moneyFormatters.set(currency, f);
  }
  return f.format(minor / 10 ** exponent(currency));
}

/** Converts a major-unit string typed by a person ("25.99") to minor units. */
export function toMinor(major: string, currency: string): number | null {
  const s = major.trim();
  if (!/^\d+(\.\d+)?$/.test(s)) return null;
  const e = exponent(currency);
  const [whole, frac = ""] = s.split(".");
  if (frac.length > e) return null;
  return Number(whole) * 10 ** e + Number(frac.padEnd(e, "0") || "0");
}

const intFmt = new Intl.NumberFormat();
export const int = (n: number) => intFmt.format(Math.round(n));

export const pct = (x: number, digits = 1) => `${(x * 100).toFixed(digits)}%`;

export function ms(n: number) {
  if (n >= 1000) return `${(n / 1000).toFixed(2)} s`;
  return `${Math.round(n)} ms`;
}

export function time(iso: string) {
  return new Date(iso).toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

export function dateTime(iso: string) {
  return new Date(iso).toLocaleString(undefined, {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });
}

export function ago(iso: string, now = Date.now()) {
  const s = Math.max(0, Math.round((now - new Date(iso).getTime()) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

export const shortId = (id: string) => `${id.slice(0, 8)}…${id.slice(-4)}`;

const MERCHANTS: Record<string, string> = {
  mch_acme_store: "Acme Online Store",
  mch_bluebird_travel: "Bluebird Travel",
  mch_nimbus_cloud: "Nimbus Cloud Services",
  mch_suspended_demo: "Suspended Demo Merchant",
};
export const merchantName = (id: string) => MERCHANTS[id] ?? id;
export const MERCHANT_IDS = Object.keys(MERCHANTS);
export const CURRENCIES = Object.keys(EXPONENT);

/** "insufficient_funds" -> "Insufficient funds" */
export function humanize(code: string) {
  const s = code.replace(/_/g, " ").toLowerCase();
  return s.charAt(0).toUpperCase() + s.slice(1);
}
