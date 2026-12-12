import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from "react";
import { api, ApiError, getToken, revokeToken, setToken, setUnauthorizedHandler } from "../api/client";
import type { Me } from "../api/types";

interface AuthState {
  me: Me | null;
  loading: boolean;
  signIn: (email: string, password: string) => Promise<void>;
  signOut: () => void;
  can: (permission: string) => boolean;
}

const AuthContext = createContext<AuthState | null>(null);

// The access token lives in sessionStorage: it survives a reload but not a
// closed tab. Signing out revokes it on the server too, so a copy of it
// (another tab, a leaked header) stops working at once. Any 401 means the
// server already refuses it, so the console just forgets it.
export function AuthProvider({ children }: { children: ReactNode }) {
  const [me, setMe] = useState<Me | null>(null);
  const [loading, setLoading] = useState(Boolean(getToken()));

  const forget = useCallback(() => {
    setToken(null);
    setMe(null);
  }, []);

  const signOut = useCallback(() => {
    void revokeToken().finally(forget);
  }, [forget]);

  useEffect(() => {
    setUnauthorizedHandler(forget);
    if (!getToken()) return;
    api<Me>("/api/v1/auth/me")
      .then(setMe)
      .catch(() => forget())
      .finally(() => setLoading(false));
  }, [forget]);

  const signIn = useCallback(async (email: string, password: string) => {
    const res = await api<{ access_token: string }>("/api/v1/auth/login", {
      method: "POST",
      body: { email, password },
    });
    setToken(res.access_token);
    try {
      setMe(await api<Me>("/api/v1/auth/me"));
    } catch (e) {
      setToken(null);
      throw e instanceof ApiError ? e : new ApiError(0, "UNKNOWN", "Could not load your account.");
    }
  }, []);

  const value = useMemo<AuthState>(
    () => ({ me, loading, signIn, signOut, can: (p) => Boolean(me?.permissions.includes(p)) }),
    [me, loading, signIn, signOut],
  );
  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
}

export function useAuth() {
  const ctx = useContext(AuthContext);
  if (!ctx) throw new Error("useAuth outside AuthProvider");
  return ctx;
}
