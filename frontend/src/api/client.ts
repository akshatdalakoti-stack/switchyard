// Thin fetch wrapper. Every non-2xx response is turned into an ApiError using
// the backend's error envelope, so screens can show the server's message.

export interface FieldIssue {
  field: string;
  issue: string;
}

export class ApiError extends Error {
  status: number;
  code: string;
  details: FieldIssue[];
  retryAfter?: number;

  constructor(status: number, code: string, message: string, details: FieldIssue[] = [], retryAfter?: number) {
    super(message);
    this.status = status;
    this.code = code;
    this.details = details;
    this.retryAfter = retryAfter;
  }
}

let token: string | null = sessionStorage.getItem("gopaycore.token");
let onUnauthorized: () => void = () => {};

export function setToken(t: string | null) {
  token = t;
  if (t) sessionStorage.setItem("gopaycore.token", t);
  else sessionStorage.removeItem("gopaycore.token");
}

export function getToken() {
  return token;
}

export function setUnauthorizedHandler(fn: () => void) {
  onUnauthorized = fn;
}

/** Reports a 401 from a request made outside api(), e.g. the event stream. */
export function notifyUnauthorized() {
  onUnauthorized();
}

/**
 * Revokes the current token on the server. Best effort: whatever the answer
 * (including a 401 for a token already revoked), the caller forgets the
 * token. Deliberately not api(), whose 401 handling would call back into
 * sign-out.
 */
export async function revokeToken() {
  if (!token) return;
  try {
    await fetch("/api/v1/auth/logout", { method: "POST", headers: { Authorization: `Bearer ${token}` } });
  } catch {
    /* offline: the token still expires on its own */
  }
}

interface RequestOptions {
  method?: string;
  body?: unknown;
  idempotencyKey?: string;
  signal?: AbortSignal;
}

export async function api<T>(path: string, opts: RequestOptions = {}): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json" };
  if (token) headers.Authorization = `Bearer ${token}`;
  if (opts.body !== undefined) headers["Content-Type"] = "application/json";
  if (opts.idempotencyKey) headers["Idempotency-Key"] = opts.idempotencyKey;

  const res = await fetch(path, {
    method: opts.method ?? "GET",
    headers,
    body: opts.body === undefined ? undefined : JSON.stringify(opts.body),
    signal: opts.signal,
  });

  const text = await res.text();
  const json = text ? safeParse(text) : undefined;

  if (!res.ok) {
    const err = (json as { error?: { code?: string; message?: string; details?: FieldIssue[] } })?.error;
    const retry = Number(res.headers.get("Retry-After")) || undefined;
    if (res.status === 401 && path !== "/api/v1/auth/login") onUnauthorized();
    throw new ApiError(
      res.status,
      err?.code ?? "HTTP_" + res.status,
      err?.message ?? `The server answered ${res.status}.`,
      err?.details ?? [],
      retry,
    );
  }
  return json as T;
}

function safeParse(text: string): unknown {
  try {
    return JSON.parse(text);
  } catch {
    return undefined;
  }
}

/** A key for one logical write. Reuse it when retrying the same action. */
export function newIdempotencyKey() {
  return crypto.randomUUID();
}
