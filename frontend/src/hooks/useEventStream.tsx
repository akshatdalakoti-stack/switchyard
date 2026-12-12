import { createContext, useContext, useEffect, useRef, useState, type ReactNode } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { getToken, notifyUnauthorized } from "../api/client";
import type { PaymentEvent } from "../api/types";

export type StreamState = "connecting" | "live" | "reconnecting" | "offline";

interface StreamContextValue {
  state: StreamState;
  events: PaymentEvent[]; // newest first, capped
  perMinute: number;
  subscribe: (fn: (e: PaymentEvent) => void) => () => void;
}

const StreamContext = createContext<StreamContextValue | null>(null);
const MAX_EVENTS = 60;

// Reads GET /api/v1/events/stream (Server-Sent Events). EventSource cannot
// send an Authorization header, so the stream is read with fetch() and parsed
// here. On disconnect it reconnects with exponential backoff (1s .. 30s).
// While events arrive, cached queries are invalidated (throttled) so tables
// and figures stay current without hammering the API.
export function EventStreamProvider({ children }: { children: ReactNode }) {
  const [state, setState] = useState<StreamState>("connecting");
  const [events, setEvents] = useState<PaymentEvent[]>([]);
  const [perMinute, setPerMinute] = useState(0);
  const listeners = useRef(new Set<(e: PaymentEvent) => void>());
  const stamps = useRef<number[]>([]);
  const qc = useQueryClient();

  useEffect(() => {
    let stopped = false;
    let backoff = 1000;
    let controller: AbortController | null = null;
    let invalidateTimer: number | undefined;

    const invalidateSoon = () => {
      if (invalidateTimer) return;
      invalidateTimer = window.setTimeout(() => {
        invalidateTimer = undefined;
        qc.invalidateQueries({ predicate: (q) => q.meta?.live === true });
      }, 1500);
    };

    const handle = (e: PaymentEvent) => {
      const now = Date.now();
      stamps.current = [...stamps.current.filter((t) => now - t < 60_000), now];
      setPerMinute(stamps.current.length);
      setEvents((prev) => [e, ...prev].slice(0, MAX_EVENTS));
      listeners.current.forEach((fn) => fn(e));
      invalidateSoon();
    };

    async function connect() {
      while (!stopped) {
        controller = new AbortController();
        try {
          const res = await fetch("/api/v1/events/stream", {
            headers: { Authorization: `Bearer ${getToken()}`, Accept: "text/event-stream" },
            signal: controller.signal,
          });
          // Signed out, deactivated or demoted elsewhere: the server ends
          // the stream and refuses the reconnect. Stop and sign out here
          // rather than retrying a dead token forever.
          if (res.status === 401) {
            notifyUnauthorized();
            return;
          }
          if (!res.ok || !res.body) throw new Error(`stream ${res.status}`);
          setState("live");
          backoff = 1000;
          const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
          let buffer = "";
          for (;;) {
            const { value, done } = await reader.read();
            if (done) break;
            buffer += value;
            let sep: number;
            while ((sep = buffer.indexOf("\n\n")) >= 0) {
              const block = buffer.slice(0, sep);
              buffer = buffer.slice(sep + 2);
              const data = block
                .split("\n")
                .filter((l) => l.startsWith("data: "))
                .map((l) => l.slice(6))
                .join("\n");
              if (data) {
                try {
                  handle(JSON.parse(data) as PaymentEvent);
                } catch {
                  /* ignore a malformed frame */
                }
              }
            }
          }
        } catch {
          if (stopped) return;
        }
        if (stopped) return;
        setState(backoff >= 8000 ? "offline" : "reconnecting");
        await new Promise((r) => setTimeout(r, backoff));
        backoff = Math.min(backoff * 2, 30_000);
      }
    }
    connect();
    const decay = window.setInterval(() => {
      const now = Date.now();
      stamps.current = stamps.current.filter((t) => now - t < 60_000);
      setPerMinute(stamps.current.length);
    }, 5000);
    return () => {
      stopped = true;
      controller?.abort();
      window.clearInterval(decay);
      if (invalidateTimer) window.clearTimeout(invalidateTimer);
    };
  }, [qc]);

  const value: StreamContextValue = {
    state,
    events,
    perMinute,
    subscribe: (fn) => {
      listeners.current.add(fn);
      return () => listeners.current.delete(fn);
    },
  };
  return <StreamContext.Provider value={value}>{children}</StreamContext.Provider>;
}

export function useEventStream() {
  const ctx = useContext(StreamContext);
  if (!ctx) throw new Error("useEventStream outside EventStreamProvider");
  return ctx;
}
