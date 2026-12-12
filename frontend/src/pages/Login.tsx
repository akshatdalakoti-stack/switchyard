import { useState } from "react";
import { ApiError } from "../api/client";
import { useAuth } from "../auth/AuthContext";
import { Seal } from "../components/Seal";

export function LoginPage() {
  const { signIn } = useAuth();
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!email.trim() || !password) return setError("Enter your email and password.");
    setBusy(true);
    setError("");
    try {
      await signIn(email, password);
    } catch (err) {
      if (err instanceof ApiError && err.status === 429) {
        const minutes = Math.max(1, Math.ceil((err.retryAfter ?? 60) / 60));
        setError(`Too many failed attempts for this account. Try again in ${minutes} minute${minutes === 1 ? "" : "s"}.`);
      } else if (err instanceof ApiError && err.status === 401) {
        setError("That email and password don't match an account.");
      } else {
        setError("The API could not be reached. Check that the backend is running.");
      }
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="grid min-h-full place-items-center p-6">
      <div className="w-full max-w-sm">
        <div className="mb-6 flex flex-col items-center gap-2">
          <Seal ok checks={1} failed={0} size={120} />
          <h1 className="text-[28px] font-medium">GoPayCore</h1>
          <p className="text-muted">Payment operations console</p>
        </div>
        <form onSubmit={submit} className="space-y-3 rounded border border-rule bg-panel p-5">
          <label className="block">
            <span className="text-sm text-muted">Email</span>
            <input className="field mt-1 w-full" type="email" autoComplete="username" placeholder="ops@gopaycore.local" value={email} onChange={(e) => setEmail(e.target.value)} />
          </label>
          <label className="block">
            <span className="text-sm text-muted">Password</span>
            <input className="field mt-1 w-full" type="password" autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} />
          </label>
          {error && (
            <p role="alert" className="text-sm text-stop">
              {error}
            </p>
          )}
          <button className="btn btn-primary w-full" disabled={busy}>
            {busy ? "Signing in…" : "Sign in"}
          </button>
        </form>
        <p className="mt-3 text-center text-sm text-muted">Simulation only: no real money, no real card data.</p>
      </div>
    </div>
  );
}
