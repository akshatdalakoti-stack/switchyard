import { useState, type ReactNode } from "react";
import { NavLink } from "react-router-dom";
import { useAuth } from "../auth/AuthContext";
import { useEventStream, type StreamState } from "../hooks/useEventStream";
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

export function Shell({ children }: { children: ReactNode }) {
  const { me, signOut } = useAuth();
  const { state, perMinute } = useEventStream();
  const { theme, toggle } = useTheme();
  const [menu, setMenu] = useState(false);
  const [sig, label] = streamSignal[state];

  return (
    <div className="flex min-h-full flex-col md:flex-row">
      <aside className="border-rule md:sticky md:top-0 md:h-screen md:w-52 md:shrink-0 md:border-r">
        <div className="flex items-center justify-between px-4 py-4 md:block">
          <div className="flex items-center gap-2 text-xl font-semibold">
            <SealMark />
            GoPayCore
          </div>
          <button className="btn md:hidden" onClick={() => setMenu(!menu)} aria-expanded={menu} aria-controls="main-nav">
            Menu
          </button>
        </div>
        <nav id="main-nav" className={`${menu ? "block" : "hidden"} px-2 pb-3 md:block`}>
          {NAV.map((n) => (
            <NavLink
              key={n.to}
              to={n.to}
              end={n.to === "/"}
              onClick={() => setMenu(false)}
              className={({ isActive }) =>
                `mb-0.5 block rounded px-3 py-2 text-base ${isActive ? "bg-raised text-ink" : "text-muted hover:text-ink"}`
              }
            >
              {n.label}
            </NavLink>
          ))}
        </nav>
      </aside>

      <div className="flex min-w-0 flex-1 flex-col">
        <header className="flex flex-wrap items-center justify-end gap-x-3 gap-y-2 border-b border-rule px-4 py-2.5 text-sm sm:gap-x-6 sm:px-5">
          <span title="Events received from Kafka in the last minute" className="mr-auto sm:mr-0">
            <span className="sm:hidden">
              <Lamp signal={sig} label={label} pulse={state === "live" && perMinute > 0} />
            </span>
            <span className="hidden sm:inline">
              <Lamp signal={sig} label={state === "live" ? `${label} · ${perMinute} events/min` : label} pulse={state === "live" && perMinute > 0} />
            </span>
          </span>
          <button className="btn" onClick={toggle} aria-label={`Switch to ${theme === "dark" ? "light" : "dark"} mode`}>
            {theme === "dark" ? "Light mode" : "Dark mode"}
          </button>
          {me && (
            <span className="hidden text-muted sm:inline">
              {me.email} <span className="text-ink">({me.role.toLowerCase()})</span>
            </span>
          )}
          <button className="btn" onClick={signOut}>
            Sign out
          </button>
        </header>
        <main className="min-w-0 flex-1 p-4 md:p-6">{children}</main>
      </div>
    </div>
  );
}

export function PageTitle({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="mb-4 flex flex-wrap items-end justify-between gap-3">
      <h1 className="text-[28px] font-medium leading-tight">{title}</h1>
      {children}
    </div>
  );
}
