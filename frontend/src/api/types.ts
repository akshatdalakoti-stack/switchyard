// Response shapes of the GoPayCore API (mirrors the Go handlers' JSON).

export type PaymentStatus =
  | "PENDING"
  | "PROCESSING"
  | "SUCCESS"
  | "FAILED"
  | "PARTIALLY_REFUNDED"
  | "REFUNDED";

export interface PaymentMethod {
  type: string;
  token: string;
  brand?: string;
}

export interface Payment {
  id: string;
  merchant_id: string;
  customer_id: string;
  amount: number;
  currency: string;
  status: PaymentStatus;
  payment_method: PaymentMethod;
  failure_code?: string;
  failure_message?: string;
  gateway?: string;
  gateway_reference?: string;
  gateway_fee: number;
  platform_fee: number;
  refunded_amount: number;
  description: string;
  metadata: Record<string, string>;
  created_by?: string;
  version: number;
  created_at: string;
  updated_at: string;
  processed_at?: string;
}

export interface StatusChange {
  from: PaymentStatus | null;
  to: PaymentStatus;
  reason: string;
  created_at: string;
}

export interface Attempt {
  gateway: string;
  outcome: "approved" | "declined" | "error" | "timeout";
  latency_ms: number;
  error?: string;
  started_at: string;
}

export interface Signal {
  rule: string;
  points: number;
  reason: string;
}

export type RiskLevel = "LOW" | "MEDIUM" | "HIGH";

export interface Assessment {
  payment_id: string;
  score: number;
  level: RiskLevel;
  decision: "ALLOW" | "REVIEW" | "BLOCK";
  signals: Signal[];
  rules_version: string;
  created_at: string;
}

export interface Refund {
  id: string;
  payment_id: string;
  amount: number;
  currency: string;
  status: "PENDING" | "SUCCEEDED" | "FAILED";
  reason?: string;
  failure_code?: string;
  gateway_reference?: string;
  created_by?: string;
  created_at: string;
  processed_at?: string;
}

export interface PaymentDetail extends Payment {
  status_history: StatusChange[];
  refunds: Refund[];
  fraud: Assessment | null;
  attempts: Attempt[];
}

export interface Pagination {
  limit: number;
  has_more: boolean;
  next_cursor?: string;
}

export interface Page<T> {
  data: T[];
  pagination: Pagination;
}

export interface Me {
  user_id: string;
  email: string;
  role: "ADMIN" | "OPERATOR" | "VIEWER";
  permissions: string[];
}

export interface Instrument {
  token: string;
  type: string;
  brand: string;
  outcome: string;
  decline_code?: string;
  description: string;
}

export interface FraudAlert extends Assessment {
  merchant_id: string;
  customer_id: string;
  amount: number;
  currency: string;
  payment_status: PaymentStatus;
}

export interface Overview {
  window_hours: number;
  generated_at: string;
  totals: { payments: number; captured: number; failed: number; in_flight: number; refunded: number };
  success_rate: number;
  avg_processing_ms: number;
  p95_processing_ms: number;
  fraud: { alerts: number; blocked: number };
  volume: {
    currency: string;
    captured: number;
    count: number;
    refunded: number;
    platform_fees: number;
    gateway_fees: number;
  }[];
  hourly: { hour: string; captured: number; failed: number }[];
  gateways: { gateway: string; captured: number; share: number }[];
  failure_codes: { code: string; count: number }[];
}

export type BreakerState = "CLOSED" | "OPEN" | "HALF_OPEN";

export interface Gateway {
  name: string;
  routable: boolean;
  fees: { basis_points: number; fixed: number };
  breaker: {
    state: BreakerState;
    recent_failures: number;
    recent_calls: number;
    consecutive_failures: number;
    opened_at?: string;
    retry_at?: string;
  };
  live: {
    gateway: string;
    score: number;
    success_rate: number;
    latency_ms: number;
    fee_rate: number;
    success_term: number;
    latency_term: number;
    fee_term: number;
  };
  counters: { attempts: number; approved: number; declined: number; errors: number; timeouts: number };
  simulation?: { outage: boolean; failure_rate: number; extra_latency_ms: number };
  stats_24h: {
    attempts: number;
    approved: number;
    declined: number;
    errors: number;
    timeouts: number;
    success_rate: number;
    approval_rate: number;
    avg_latency_ms: number;
    p95_latency_ms: number;
    captured: { currency: string; payments: number; amount: number; gateway_fees: number }[];
  };
}

export interface LedgerAccount {
  code: string;
  type: "ASSET" | "LIABILITY" | "REVENUE" | "EXPENSE" | "EQUITY";
  currency: string;
  balance: number;
  net: number;
  created_at: string;
}

export interface LedgerEntry {
  id: number;
  journal_id: string;
  journal_kind: "PAYMENT_CAPTURE" | "REFUND";
  payment_id: string;
  refund_id?: string;
  account_code: string;
  account_type: LedgerAccount["type"];
  direction: "DEBIT" | "CREDIT";
  amount: number;
  currency: string;
  created_at: string;
}

export interface ReconciliationCheck {
  name: string;
  description: string;
  ok: boolean;
  violations: number;
  samples?: string[];
}

export interface Reconciliation {
  ok: boolean;
  checked_at: string;
  duration_ms: number;
  journals: number;
  entries: number;
  accounts: number;
  checks: ReconciliationCheck[];
}

export interface HealthComponent {
  status: "up" | "down" | "draining";
  latency_ms: number;
  error?: string;
}

export interface Health {
  status: "up" | "down" | "draining";
  service: string;
  build: { version: string; commit?: string; go_version: string };
  uptime_seconds: number;
  components: Record<string, HealthComponent>;
  checked_at: string;
}

export type EventType =
  | "PaymentCreated"
  | "PaymentProcessed"
  | "PaymentFailed"
  | "FraudDetected"
  | "PaymentRefunded";

export interface PaymentEvent {
  id: string;
  type: EventType;
  version: number;
  occurred_at: string;
  aggregate_id: string;
  data: {
    payment_id: string;
    merchant_id?: string;
    customer_id?: string;
    amount?: number;
    currency?: string;
    status?: string;
    gateway?: string;
    failure_code?: string;
    level?: string;
    score?: number;
    rules?: string[];
    refunded_total?: number;
  };
}
