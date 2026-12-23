// Administrators control here who can sign in: bans, required claims, and
// the administrator role.
import { Navigate } from "@solidjs/router";
import { createResource, createSignal, For, Show, type Component } from "solid-js";
import type { AccessUser } from "~/gen/types.gen";
import AdminNav from "~/components/AdminNav";
import { api } from "~/lib/api";
import { errorMessage } from "~/lib/errors";
import { useSession } from "~/lib/session";
import "./AccessAdminPage.css";

const splitDomains = (text: string): string[] => text.split(/[\s,]+/).filter((item) => item !== "");

const AccessAdmin: Component = () => {
  const session = useSession();
  const [error, setError] = createSignal<string | null>(null);
  const [busy, setBusy] = createSignal(false);

  const [denyRules, { refetch: refetchDeny }] = createResource(() => api.access.listDenyRules({}).then((r) => r.rules));
  const [claimRules, { refetch: refetchClaims }] = createResource(() =>
    api.access.listClaimRules({}).then((r) => r.rules),
  );

  const [search, setSearch] = createSignal("");
  const [appliedSearch, setAppliedSearch] = createSignal("");
  const loadPage = (query: string, cursor?: string) =>
    api.access.listUsers({ ...(query === "" ? {} : { query }), ...(cursor === undefined ? {} : { cursor }) });
  const [people, { mutate: setPeople, refetch: refetchPeople }] = createResource(
    () => ({ query: appliedSearch() }),
    ({ query }) => loadPage(query),
  );

  const [pattern, setPattern] = createSignal("");
  const [reason, setReason] = createSignal("");

  const [claimType, setClaimType] = createSignal("");
  const [expectedValue, setExpectedValue] = createSignal("");
  const [trustHome, setTrustHome] = createSignal(true);
  const [signers, setSigners] = createSignal("");

  /** Run one change, show its error, and always read the result back. */
  const change = async (action: () => Promise<unknown>): Promise<boolean> => {
    setBusy(true);
    setError(null);
    try {
      await action();
      await Promise.all([refetchDeny(), refetchClaims(), refetchPeople()]);
      return true;
    } catch (err) {
      setError(errorMessage(err));
      return false;
    } finally {
      setBusy(false);
    }
  };

  const deny = async (event: Event): Promise<void> => {
    event.preventDefault();
    const note = reason().trim();
    const request = { pattern: pattern().trim(), ...(note === "" ? {} : { reason: note }) };
    if (await change(() => api.access.addDenyRule(request))) {
      setPattern("");
      setReason("");
    }
  };

  const saveClaimRule = async (event: Event): Promise<void> => {
    event.preventDefault();
    if (!window.confirm("Save this rule? Everyone except administrators is signed out and must meet it to sign in again.")) return;
    const value = expectedValue();
    const request = {
      claimType: claimType().trim(),
      ...(value === "" ? {} : { expectedValue: value }),
      trustHomeDomain: trustHome(),
      trustedSigners: splitDomains(signers()),
    };
    if (await change(() => api.access.setClaimRule(request))) {
      setClaimType("");
      setExpectedValue("");
      setTrustHome(true);
      setSigners("");
    }
  };

  const ban = (person: AccessUser): void => {
    if (!window.confirm(`Ban ${person.profile.displayName || person.profile.handle}? They are signed out at once.`)) return;
    void change(() =>
      api.access.addDenyRule({
        pattern: `${person.linkkeysUserId}@${person.profile.linkkeysDomain}`,
        reason: `@${person.profile.handle}`,
      }),
    );
  };

  const loadMore = async (): Promise<void> => {
    const current = people.latest;
    if (current?.nextCursor === undefined) return;
    try {
      const next = await loadPage(appliedSearch(), current.nextCursor);
      setPeople({ ...next, users: [...current.users, ...next.users] });
    } catch (err) {
      setError(errorMessage(err));
    }
  };

  const isAdmin = (person: AccessUser): boolean => person.profile.roles.includes("admin");

  return (
    <section class="settings-page access-admin">
      <header>
        <AdminNav />
        <h1>Access</h1>
        <p>Every linkkeys identity can sign in, unless a rule here stops it. Anyone can read without an account.</p>
      </header>

      <Show when={error()}>
        <p class="form-error" role="alert">{error()}</p>
      </Show>

      <section class="settings-section">
        <h2>Denied identities</h2>
        <p>
          Deny a domain (<code>example.com</code>), a pattern (<code>*.example.com</code>), or one person
          (<code>user-id@example.com</code>). To ban someone who has an account, use the list of people below.
        </p>
        <form class="inline-form" onSubmit={(event) => void deny(event)}>
          <label>
            Domain or pattern
            <input value={pattern()} spellcheck={false} autocapitalize="none" onInput={(e) => setPattern(e.currentTarget.value)} />
          </label>
          <label>
            Note for administrators (optional)
            <input value={reason()} maxLength={500} onInput={(e) => setReason(e.currentTarget.value)} />
          </label>
          <button type="submit" disabled={busy() || pattern().trim() === ""}>Deny</button>
        </form>
        <Show when={(denyRules.latest?.length ?? 0) > 0} fallback={<p class="rail-status">Nobody is denied.</p>}>
          <ul class="settings-list">
            <For each={denyRules.latest}>
              {(rule) => (
                <li>
                  <div>
                    <code>{rule.pattern}</code>
                    <Show when={rule.reason}>
                      <small>{rule.reason}</small>
                    </Show>
                  </div>
                  <button
                    type="button"
                    disabled={busy()}
                    aria-label={`Allow ${rule.pattern}`}
                    onClick={() => void change(() => api.access.removeDenyRule(rule.id))}
                  >
                    Allow
                  </button>
                </li>
              )}
            </For>
          </ul>
        </Show>
      </section>

      <section class="settings-section">
        <h2>Required claims</h2>
        <p>
          A person must have every claim in this list to sign in, each one signed by a domain that you trust for it.
          Administrators are exempt.
        </p>
        <form class="inline-form" onSubmit={(event) => void saveClaimRule(event)}>
          <label>
            Claim type
            <input
              value={claimType()}
              placeholder="email"
              spellcheck={false}
              autocapitalize="none"
              onInput={(e) => setClaimType(e.currentTarget.value)}
            />
          </label>
          <label>
            Expected value (optional)
            <input value={expectedValue()} placeholder="any value" onInput={(e) => setExpectedValue(e.currentTarget.value)} />
          </label>
          <label>
            Trusted signers
            <input
              value={signers()}
              placeholder="gov.example, school.example"
              spellcheck={false}
              autocapitalize="none"
              onInput={(e) => setSigners(e.currentTarget.value)}
            />
          </label>
          <label class="settings-toggle">
            <input type="checkbox" checked={trustHome()} onChange={(e) => setTrustHome(e.currentTarget.checked)} />
            Also trust the person's own domain
          </label>
          <button
            type="submit"
            disabled={busy() || claimType().trim() === "" || (!trustHome() && splitDomains(signers()).length === 0)}
          >
            Save rule
          </button>
        </form>
        <Show when={(claimRules.latest?.length ?? 0) > 0} fallback={<p class="rail-status">No claims are required.</p>}>
          <ul class="settings-list">
            <For each={claimRules.latest}>
              {(rule) => (
                <li>
                  <div>
                    <code>
                      {rule.claimType}
                      {rule.expectedValue === undefined ? "" : ` = ${rule.expectedValue}`}
                    </code>
                    <small>
                      Signed by {[...(rule.trustHomeDomain ? ["the person's own domain"] : []), ...rule.trustedSigners].join(" or ")}
                    </small>
                  </div>
                  <button
                    type="button"
                    disabled={busy()}
                    aria-label={`Remove the rule for ${rule.claimType}`}
                    onClick={() => void change(() => api.access.removeClaimRule(rule.id))}
                  >
                    Remove
                  </button>
                </li>
              )}
            </For>
          </ul>
        </Show>
      </section>

      <section class="settings-section">
        <h2>People</h2>
        <form
          class="inline-form"
          onSubmit={(event) => {
            event.preventDefault();
            setAppliedSearch(search().trim());
          }}
        >
          <label>
            Handle, name, domain, or user id
            <input type="search" value={search()} onInput={(e) => setSearch(e.currentTarget.value)} />
          </label>
          <button type="submit">Search</button>
        </form>
        <Show when={(people.latest?.users.length ?? 0) > 0} fallback={<p class="rail-status">No people found.</p>}>
          <ul class="settings-list">
            <For each={people.latest?.users}>
              {(person) => (
                <li>
                  <div>
                    <span>
                      <strong>{person.profile.displayName || person.profile.handle}</strong> @{person.profile.handle}
                      <Show when={isAdmin(person)}>
                        {" "}<span class="role-badge">Administrator</span>
                      </Show>
                      <Show when={person.denied}>
                        {" "}<span class="role-badge">Denied</span>
                      </Show>
                    </span>
                    <small class="mono">{person.linkkeysUserId}@{person.profile.linkkeysDomain}</small>
                  </div>
                  <Show when={person.profile.id !== session.user()?.id}>
                    <div class="access-actions">
                      <Show when={!person.denied}>
                        <button
                          type="button"
                          disabled={busy()}
                          onClick={() => void change(() => api.access.setAdmin({ userId: person.profile.id, admin: !isAdmin(person) }))}
                        >
                          {isAdmin(person) ? "Remove administrator" : "Make administrator"}
                        </button>
                      </Show>
                      <Show when={!person.denied && !isAdmin(person)}>
                        <button type="button" class="danger-button" disabled={busy()} onClick={() => ban(person)}>
                          Ban
                        </button>
                      </Show>
                    </div>
                  </Show>
                </li>
              )}
            </For>
          </ul>
        </Show>
        <Show when={people.latest?.nextCursor !== undefined}>
          <button type="button" class="btn-ghost" onClick={() => void loadMore()}>Show more</button>
        </Show>
      </section>
    </section>
  );
};

// The guard is a separate component so that the page does not call
// administrator operations for anyone else.
const AccessAdminPage: Component = () => {
  const session = useSession();
  return (
    <Show when={!session.loading()} fallback={<p class="page-status">Loading…</p>}>
      <Show when={session.user()?.roles.includes("admin")} fallback={<Navigate href="/" />}>
        <AccessAdmin />
      </Show>
    </Show>
  );
};

export default AccessAdminPage;
