import { useEffect, useRef, useState, type ReactNode } from "react";
import { NavLink } from "react-router-dom";
import { useAuth } from "../auth/AuthContext";
import { useGateways, useOverview } from "../api/queries";
import { useEventStream, type StreamState } from "../hooks/useEventStream";
import { int } from "../lib/format";
import { Lamp, type Signal } from "./ui";
import { SealMark } from "./Seal";

const NAV = [
  { to: "/", label: "Overview" },
  { to: "/transactions", label: "Transactions" },
  { to: "/fraud", label: "Fraud" },
  { to: "/gateways", label: "Gateways" },
  { to: "/ledger", label: "Ledger" },
  { to: "/health", label: "System health" },
];

const streamSignal: Record<StreamState, [Signal, string]> = {
  connecting: ["caution", "Connecting"],
  live: ["go", "Live"],
  reconnecting: ["caution", "Reconnecting"],
  offline: ["stop", "Stream offline"],
};

interface Badge {
  text: string;
  /** Read after the link's label by screen readers. */
  spoken: string;
  stop?: boolean;
}

/** Work waiting on a page, shown beside its link so it is visible from any page. */
function useNavBadges(): Record<string, Badge | undefined> {
  const overview = useOverview();
  const gateways = useGateways(15_000);
  const o = overview.data;
  const review = o ? o.fraud.alerts - o.fraud.blocked : 0;
  const down = gateways.data?.data.filter((g) => g.routable && g.breaker.state === "OPEN").length ?? 0;
  return {
    "/fraud": review > 0 ? { text: int(review), spoken: `${int(review)} sent for review` } : undefined,
    "/gateways": down > 0 ? { text: `${down} down`, spoken: `${down} with the breaker open`, stop: true } : undefined,
  };
}

function useTheme() {
  const [theme, setTheme] = useState(() => document.documentElement.dataset.theme ?? "dark");
  const toggle = () => {
    const next = theme === "dark" ? "light" : "dark";
    document.documentElement.dataset.theme = next;
    localStorage.setItem("gopaycore.theme", next);
    setTheme(next);
  };
  return { theme, toggle };
}

function AccountMenu() {
  const { me, signOut } = useAuth();
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && setOpen(false);
    const onPointer = (e: PointerEvent) => !ref.current?.contains(e.target as Node) && setOpen(false);
    window.addEventListener("keydown", onKey);
    document.addEventListener("pointerdown", onPointer);
    return () => {
      window.removeEventListener("keydown", onKey);
      document.removeEventListener("pointerdown", onPointer);
    };
  }, [open]);
  if (!me) return null;
  return (
    <div ref={ref} className="relative">
      <button className="icon-btn" onClick={() => setOpen(!open)} aria-expanded={open} aria-controls="account-menu" aria-label={`Account: ${me.email}`}>
        {me.email.slice(0, 2).toUpperCase()}
      </button>
      {open && (
        <div id="account-menu" className="absolute right-0 z-30 mt-2 w-64 rounded-md border border-rule bg-panel p-3 shadow-lg">
          <p className="truncate font-medium">{me.email}</p>
          <p className="text-sm text-muted">Signed in as {me.role.toLowerCase()}</p>
          <button className="btn mt-3 w-full" onClick={signOut}>
            Sign out
          </button>
        </div>
      )}
    </div>
  );
}

export function Shell({ children }: { children: ReactNode }) {
  const { state, perMinute } = useEventStream();
  const { theme, toggle } = useTheme();
  const badges = useNavBadges();
  const [menu, setMenu] = useState(false);
  const [sig, label] = streamSignal[state];

  return (
    <div className="flex min-h-full flex-col md:flex-row">
      <aside className="side bg-side text-side-ink md:sticky md:top-0 md:h-screen md:w-56 md:shrink-0">
        <div className="flex items-center justify-between px-4 py-4 md:block">
          <div className="flex items-center gap-2.5 text-xl font-semibold text-side-active-ink">
            <SealMark />
            GoPayCore
          </div>
          <button className="btn md:hidden" onClick={() => setMenu(!menu)} aria-expanded={menu} aria-controls="main-nav">
            Menu
          </button>
        </div>
        <nav id="main-nav" aria-label="Main" className={`${menu ? "block" : "hidden"} px-2 pb-3 md:block`}>
          {NAV.map((n) => {
            const badge = badges[n.to];
            return (
              <NavLink
                key={n.to}
                to={n.to}
                end={n.to === "/"}
                onClick={() => setMenu(false)}
                className={({ isActive }) =>
                  `mb-0.5 flex items-center justify-between gap-2 rounded-md px-3 py-2.5 text-base ${
                    isActive ? "bg-side-active font-semibold text-side-active-ink" : "hover:bg-side-active hover:text-side-active-ink"
                  }`
                }
              >
                <span>{n.label}</span>
                {badge && (
                  <span
                    className={`min-w-[22px] rounded-full px-2 text-center text-sm font-medium ${badge.stop ? "bg-stop text-on-stop" : "bg-side-ink text-side"}`}
                  >
                    <span aria-hidden="true">{badge.text}</span>
                    <span className="sr-only">, {badge.spoken}</span>
                  </span>
                )}
              </NavLink>
            );
          })}
        </nav>
      </aside>

      <div className="flex min-w-0 flex-1 flex-col">
        <header className="flex flex-wrap items-center justify-end gap-x-3 gap-y-2 border-b border-rule px-4 py-2.5 text-sm sm:px-6">
          <span
            title="Events received from Kafka in the last minute"
            className="mr-auto inline-flex min-h-9 items-center rounded-full border border-rule bg-panel px-3 sm:mr-0"
          >
            <span className="sm:hidden">
              <Lamp signal={sig} label={label} pulse={state === "live" && perMinute > 0} />
            </span>
            <span className="hidden sm:inline">
              <Lamp signal={sig} label={state === "live" ? `${label}, ${perMinute} events a minute` : label} pulse={state === "live" && perMinute > 0} />
            </span>
          </span>
          <button className="icon-btn" onClick={toggle} aria-label={`Switch to ${theme === "dark" ? "light" : "dark"} mode`}>
            {theme === "dark" ? (
              <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" aria-hidden="true">
                <circle cx="12" cy="12" r="4.5" />
                <path d="M12 2v2.5M12 19.5V22M2 12h2.5M19.5 12H22M4.9 4.9l1.8 1.8M17.3 17.3l1.8 1.8M4.9 19.1l1.8-1.8M17.3 6.7l1.8-1.8" />
              </svg>
            ) : (
              <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" aria-hidden="true">
                <path d="M20 14.5A8 8 0 1 1 9.5 4a6.5 6.5 0 0 0 10.5 10.5Z" />
              </svg>
            )}
          </button>
          <AccountMenu />
        </header>
        <main className="min-w-0 flex-1 p-4 md:p-7">{children}</main>
      </div>
    </div>
  );
}

export function PageTitle({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="mb-5 flex flex-wrap items-end justify-between gap-3">
      <h1 className="text-[32px] font-semibold leading-tight">{title}</h1>
      {children}
    </div>
  );
}
