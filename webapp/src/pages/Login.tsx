import { errorMessage } from "~/lib/errors";
import { createSignal, type Component } from "solid-js";
import { useSession } from "~/lib/session";

const Login: Component = () => {
  const session = useSession();
  const [identity, setIdentity] = createSignal("");
  const [submitting, setSubmitting] = createSignal(false);
  const [error, setError] = createSignal<string | null>(null);

  const onSubmit = async (e: SubmitEvent): Promise<void> => {
    e.preventDefault();
    const value = identity().trim();
    if (value.length === 0) {
      setError("Enter your linkkeys identity, for example you@example.com.");
      return;
    }
    setSubmitting(true);
    setError(null);
    try {
      await session.login(value);
    } catch (err) {
      setError(errorMessage(err));
      setSubmitting(false);
    }
  };

  return (
    <section class="login-page">
      <h2>Log in</h2>
      <p>Use your linkkeys identity from any domain. You sign in at your own domain, then come back here.</p>
      <form onSubmit={(e) => void onSubmit(e)}>
        <label>
          Identity
          <input
            type="text"
            autocomplete="username"
            autocapitalize="none"
            spellcheck={false}
            placeholder="you@example.com"
            value={identity()}
            disabled={submitting()}
            onInput={(e) => setIdentity(e.currentTarget.value)}
          />
        </label>
        <button type="submit" disabled={submitting()}>
          {submitting() ? "Redirecting…" : "Continue"}
        </button>
      </form>
      {error() && <p class="form-error">{error()}</p>}
    </section>
  );
};

export default Login;
