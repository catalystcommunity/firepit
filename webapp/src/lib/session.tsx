// Session state is shared by the login pages and the application shell.
// The session itself is httpOnly-cookie-based (PLANDOC.md §3: "Sessions are
// firepit's; linkkeys only verifies identity") — there is no token this
// module can read, so `whoami` on boot is the *only* source of truth for
// "who is logged in, if anyone." A `ServiceErrorRefusal` with code
// `Unauthenticated` is the expected shape of "nobody's logged in" (see
// `api/internal/csilservices/auth.go`'s `Whoami`) and is never surfaced as
// an error to the UI; any other failure (network down, 500, ...) is kept
// distinct so the top bar can say "couldn't reach the server" instead of
// silently rendering as logged-out.
import {
  createContext,
  createSignal,
  onMount,
  useContext,
  type Accessor,
  type ParentComponent,
} from "solid-js";
import type { UserProfile } from "~/gen/types.gen";
import { api } from "./api";
import { errorMessage, isUnauthenticated } from "./errors";

export interface SessionContextValue {
  /** The caller's profile, or `null` while logged out (a supported, normal state — anonymous read). */
  user: Accessor<UserProfile | null>;
  /** True until the first whoami (boot, or after a login/logout) resolves. */
  loading: Accessor<boolean>;
  /** Set only for an *unexpected* whoami failure — never for "no session". */
  error: Accessor<string | null>;
  /** Begin login for `name@domain` or `domain`: begin-login, then send the browser to the returned IDP URL. */
  login(identity: string): Promise<void>;
  /** Clear the session cookie server-side and reset local state. */
  logout(): Promise<void>;
  /** Re-run whoami (AuthCallback calls this after landing back from the IDP). */
  refresh(): Promise<void>;
}

const SessionContext = createContext<SessionContextValue>();

export const SessionProvider: ParentComponent = (props) => {
  const [user, setUser] = createSignal<UserProfile | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  const refresh = async (): Promise<void> => {
    setLoading(true);
    try {
      const profile = await api.auth.whoami({});
      setUser(profile);
      setError(null);
    } catch (err) {
      setUser(null);
      // Anonymous is a normal, expected outcome — only a genuinely
      // unexpected failure (network/5xx/etc.) is surfaced via `error`.
      setError(isUnauthenticated(err) ? null : errorMessage(err));
    } finally {
      setLoading(false);
    }
  };

  const login = async (identity: string): Promise<void> => {
    const at = identity.lastIndexOf("@");
    const username = identity.slice(0, Math.max(at, 0));
    const domain = identity.slice(at + 1);
    const resp = await api.auth.beginLogin({ domain });
    // A real login leaves the SPA entirely (form POST to the linkkeys IDP,
    // which eventually posts back to /auth/callback) — this never returns in
    // practice. Guarded for non-browser test environments.
    if (typeof window === "undefined") return;
    if (resp.signedRequest === undefined) {
      window.location.href = resp.redirectUrl;
      return;
    }
    // Post-quantum signed requests are too large for a URL query.
    const form = document.createElement("form");
    form.method = "post";
    form.action = resp.redirectUrl;
    const fields: Record<string, string> = { signed_request: resp.signedRequest };
    // Only a hint: the identity provider fills in its login form with it.
    if (username !== "") fields.username = username;
    for (const [name, value] of Object.entries(fields)) {
      const field = document.createElement("input");
      field.type = "hidden";
      field.name = name;
      field.value = value;
      form.append(field);
    }
    document.body.append(form);
    form.submit();
  };

  const logout = async (): Promise<void> => {
    try {
      await api.auth.logout({});
    } finally {
      setUser(null);
      setError(null);
    }
  };

  onMount(() => {
    void refresh();
  });

  const value: SessionContextValue = { user, loading, error, login, logout, refresh };

  return <SessionContext.Provider value={value}>{props.children}</SessionContext.Provider>;
};

export function useSession(): SessionContextValue {
  const ctx = useContext(SessionContext);
  if (!ctx) throw new Error("useSession() must be called within a <SessionProvider>");
  return ctx;
}
