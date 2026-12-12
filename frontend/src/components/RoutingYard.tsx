import { useEffect, useRef, useState } from "react";
import type { Gateway, PaymentEvent } from "../api/types";
import { useEventStream } from "../hooks/useEventStream";
import { pct } from "../lib/format";

interface Car {
  id: string;
  path: string;
  tone: "go" | "stop";
}

interface Geometry {
  w: number; // viewBox width
  jx: number; // junction x
  lampX: number;
  name: number; // font sizes in viewBox units
  note: number;
}

// On a phone the full drawing would shrink to half size and its labels with
// it, so narrow screens get a shorter lead-in and larger type instead.
const WIDE: Geometry = { w: 680, jx: 250, lampX: 520, name: 16, note: 13 };
const COMPACT: Geometry = { w: 480, jx: 80, lampX: 300, name: 21, note: 17 };
const IN_Y = 135;

function trackPath(g: Geometry, y: number) {
  return `M 24 ${IN_Y} L ${g.jx} ${IN_Y} C ${g.jx + 70} ${IN_Y} ${g.jx + 70} ${y} ${g.jx + 150} ${y} L ${g.lampX - 14} ${y}`;
}

const narrowQuery = "(max-width: 639px)";

function useNarrow() {
  const [narrow, setNarrow] = useState(() => window.matchMedia(narrowQuery).matches);
  useEffect(() => {
    const mq = window.matchMedia(narrowQuery);
    const onChange = () => setNarrow(mq.matches);
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, []);
  return narrow;
}

const reducedMotion = () => window.matchMedia("(prefers-reduced-motion: reduce)").matches;

function AnimatedCar({ car, onDone }: { car: Car; onDone: (id: string) => void }) {
  const anim = useRef<SVGAnimateMotionElement>(null);
  useEffect(() => {
    anim.current?.beginElement();
    const t = setTimeout(() => onDone(car.id), 1500);
    return () => clearTimeout(t);
  }, [car.id, onDone]);
  return (
    <rect x="-8" y="-5" width="16" height="10" rx="2" fill={car.tone === "go" ? "var(--ink)" : "var(--stop)"}>
      <animateMotion ref={anim} dur="1.4s" begin="indefinite" fill="freeze" path={car.path} rotate="auto" />
    </rect>
  );
}

/**
 * Payments as rail traffic: everything enters on the left, the router sends
 * each one down a gateway's track, and declined or blocked payments go to
 * the siding. Track weight is the gateway's share of captured payments; the
 * lamp is its circuit breaker.
 */
export function RoutingYard({ gateways, shares }: { gateways: Gateway[]; shares: Record<string, number> }) {
  const { subscribe } = useEventStream();
  const [cars, setCars] = useState<Car[]>([]);
  const geo = useNarrow() ? COMPACT : WIDE;
  const routable = gateways.filter((g) => g.routable).sort((a, b) => a.name.localeCompare(b.name));
  const gap = 62;
  const firstY = IN_Y - ((routable.length - 1) * gap) / 2 - 22;
  const ys = Object.fromEntries(routable.map((g, i) => [g.name, firstY + i * gap]));
  const sidingY = firstY + routable.length * gap + 12;
  const height = sidingY + 40;

  const ysRef = useRef(ys);
  const geoRef = useRef(geo);
  useEffect(() => {
    ysRef.current = ys;
    geoRef.current = geo;
  });
  useEffect(() => {
    if (reducedMotion()) return;
    return subscribe((e: PaymentEvent) => {
      let path: string | null = null;
      let tone: Car["tone"] = "go";
      if (e.type === "PaymentProcessed" && e.data.gateway && ysRef.current[e.data.gateway] !== undefined) {
        path = trackPath(geoRef.current, ysRef.current[e.data.gateway]);
      } else if (e.type === "PaymentFailed") {
        path = trackPath(geoRef.current, sidingY);
        tone = "stop";
      }
      if (path) setCars((c) => [...c.slice(-24), { id: e.id, path: path!, tone }]);
    });
  }, [subscribe, sidingY]);

  const done = (id: string) => setCars((c) => c.filter((x) => x.id !== id));

  return (
    <svg viewBox={`0 0 ${geo.w} ${height}`} className="w-full" role="img" aria-label="Live routing yard: payments flowing to gateways">
      <title>Routing yard</title>
      <text x="24" y={IN_Y - 14} fontSize={geo.note} fill="var(--muted)">
        {geo === COMPACT ? "Incoming" : "Incoming payments"}
      </text>
      <line x1="24" y1={IN_Y} x2={geo.jx} y2={IN_Y} stroke="var(--track)" strokeWidth="4" strokeLinecap="round" />
      {routable.map((g) => {
        const y = ys[g.name];
        const state = g.breaker.state;
        const lamp = state === "CLOSED" ? "var(--go)" : state === "HALF_OPEN" ? "var(--caution)" : "var(--stop)";
        const share = shares[g.name] ?? 0;
        const stateText = state === "CLOSED" ? "running" : state === "HALF_OPEN" ? "probing" : "breaker open";
        return (
          <g key={g.name}>
            <path
              d={trackPath(geo, y)}
              fill="none"
              stroke={state === "OPEN" ? "var(--stop)" : "var(--go)"}
              strokeOpacity={state === "OPEN" ? 0.6 : 0.9}
              strokeWidth={2 + share * 8}
              strokeDasharray={state === "OPEN" ? "6 6" : undefined}
              strokeLinecap="round"
            />
            <circle cx={geo.lampX} cy={y} r="9" fill={lamp} />
            <text x={geo.lampX + 20} y={y - 3} fontSize={geo.name} fontWeight="500" fill="var(--ink)">
              {g.name}
            </text>
            <text x={geo.lampX + 20} y={y + geo.note + 2} fontSize={geo.note} fill="var(--muted)">
              {pct(share, 0)} · {stateText}
            </text>
          </g>
        );
      })}
      <path d={trackPath(geo, sidingY)} fill="none" stroke="var(--stop)" strokeOpacity="0.5" strokeWidth="2" strokeDasharray="4 6" />
      <text x={geo.lampX + 20} y={sidingY + 5} fontSize={geo.note} fill="var(--muted)">
        Declined or blocked
      </text>
      {cars.map((c) => (
        <AnimatedCar key={c.id} car={c} onDone={done} />
      ))}
    </svg>
  );
}
