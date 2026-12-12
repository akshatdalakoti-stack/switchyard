import { lazy, Suspense } from "react";
import { BrowserRouter, Navigate, Route, Routes } from "react-router-dom";
import { useAuth } from "./auth/AuthContext";
import { EventStreamProvider } from "./hooks/useEventStream";
import { Shell } from "./components/Shell";
import { Loading } from "./components/ui";
import { LoginPage } from "./pages/Login";

// Pages load on demand; the chart library only ships with pages that chart.
const OverviewPage = lazy(() => import("./pages/Overview").then((m) => ({ default: m.OverviewPage })));
const TransactionsPage = lazy(() => import("./pages/Transactions").then((m) => ({ default: m.TransactionsPage })));
const FraudPage = lazy(() => import("./pages/Fraud").then((m) => ({ default: m.FraudPage })));
const GatewaysPage = lazy(() => import("./pages/Gateways").then((m) => ({ default: m.GatewaysPage })));
const LedgerPage = lazy(() => import("./pages/Ledger").then((m) => ({ default: m.LedgerPage })));
const HealthPage = lazy(() => import("./pages/Health").then((m) => ({ default: m.HealthPage })));

export default function App() {
  const { me, loading } = useAuth();
  if (loading) return <Loading label="Signing you in" />;
  if (!me) return <LoginPage />;
  return (
    <BrowserRouter>
      <EventStreamProvider>
        <Shell>
          <Suspense fallback={<Loading />}>
          <Routes>
            <Route path="/" element={<OverviewPage />} />
            <Route path="/transactions" element={<TransactionsPage />} />
            <Route path="/fraud" element={<FraudPage />} />
            <Route path="/gateways" element={<GatewaysPage />} />
            <Route path="/ledger" element={<LedgerPage />} />
            <Route path="/health" element={<HealthPage />} />
            <Route path="*" element={<Navigate to="/" replace />} />
          </Routes>
          </Suspense>
        </Shell>
      </EventStreamProvider>
    </BrowserRouter>
  );
}
