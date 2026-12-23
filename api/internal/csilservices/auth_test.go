package csilservices

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/catalystcommunity/firepit/api/internal/config"
	"github.com/catalystcommunity/firepit/api/internal/csil"
	"github.com/catalystcommunity/firepit/api/internal/linkkeys"
	"github.com/catalystcommunity/firepit/api/internal/store"
)

// --- handle/display-name derivation (pure, no I/O) ---

func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"Ada Lovelace":    "ada-lovelace",
		"  spaced  out  ": "spaced-out",
		"already-slug":    "already-slug",
		"Emoji🎉Party":     "emoji-party",
		"---":             "",
		"":                "",
		"MiXeD_Case.99":   "mixed-case-99",
	}
	for in, want := range cases {
		if got := slugify(in); got != want {
			t.Errorf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeriveHandleCandidate(t *testing.T) {
	t.Run("prefers a released handle claim", func(t *testing.T) {
		claims := map[string]string{"handle": "Ada H.", "display_name": "someone else"}
		a := &linkkeys.Assertion{UserID: "u1", DisplayName: "assertion name"}
		require.Equal(t, "ada-h", deriveHandleCandidate(claims, a))
	})

	t.Run("falls back to a released display_name claim", func(t *testing.T) {
		claims := map[string]string{"display_name": "Grace Hopper"}
		a := &linkkeys.Assertion{UserID: "u1", DisplayName: "assertion name"}
		require.Equal(t, "grace-hopper", deriveHandleCandidate(claims, a))
	})

	t.Run("falls back to the assertion's own display name", func(t *testing.T) {
		a := &linkkeys.Assertion{UserID: "u1", DisplayName: "Margaret Hamilton"}
		require.Equal(t, "margaret-hamilton", deriveHandleCandidate(nil, a))
	})

	t.Run("falls back to the raw linkkeys user id", func(t *testing.T) {
		a := &linkkeys.Assertion{UserID: "user-42"}
		require.Equal(t, "user-42", deriveHandleCandidate(nil, a))
	})

	t.Run("falls back to the literal 'user' when everything strips to nothing", func(t *testing.T) {
		a := &linkkeys.Assertion{UserID: "🎉🎉🎉"}
		require.Equal(t, "user", deriveHandleCandidate(nil, a))
	})

	t.Run("empty claim values are skipped in favor of the next signal", func(t *testing.T) {
		claims := map[string]string{"handle": "   ", "display_name": "Katherine Johnson"}
		a := &linkkeys.Assertion{UserID: "u1"}
		require.Equal(t, "katherine-johnson", deriveHandleCandidate(claims, a))
	})
}

func TestResolveDisplayName(t *testing.T) {
	t.Run("prefers a released display_name claim", func(t *testing.T) {
		claims := map[string]string{"display_name": "Claimed Name"}
		a := &linkkeys.Assertion{DisplayName: "Assertion Name"}
		require.Equal(t, "Claimed Name", resolveDisplayName(claims, a))
	})
	t.Run("falls back to the assertion's display name absent a claim", func(t *testing.T) {
		a := &linkkeys.Assertion{DisplayName: "Assertion Name"}
		require.Equal(t, "Assertion Name", resolveDisplayName(nil, a))
	})
	t.Run("an empty claim value doesn't override the assertion", func(t *testing.T) {
		claims := map[string]string{"display_name": ""}
		a := &linkkeys.Assertion{DisplayName: "Assertion Name"}
		require.Equal(t, "Assertion Name", resolveDisplayName(claims, a))
	})
}

// --- assertion expiry ---

func TestAssertionExpired(t *testing.T) {
	t.Run("empty expires_at is treated as not expired", func(t *testing.T) {
		expired, err := assertionExpired(&linkkeys.Assertion{})
		require.NoError(t, err)
		require.False(t, expired)
	})
	t.Run("future expiry is not expired", func(t *testing.T) {
		expired, err := assertionExpired(&linkkeys.Assertion{ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
		require.NoError(t, err)
		require.False(t, expired)
	})
	t.Run("past expiry is expired", func(t *testing.T) {
		expired, err := assertionExpired(&linkkeys.Assertion{ExpiresAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)})
		require.NoError(t, err)
		require.True(t, expired)
	})
	t.Run("malformed expiry is an error", func(t *testing.T) {
		_, err := assertionExpired(&linkkeys.Assertion{ExpiresAt: "not-a-timestamp"})
		require.Error(t, err)
	})
}

// --- BuildPKIClient ---

func TestBuildPKIClient(t *testing.T) {
	t.Run("http transport with no PKI URL is unconfigured", func(t *testing.T) {
		require.Nil(t, BuildPKIClient(config.Config{LinkkeysTransport: "http"}))
	})
	t.Run("http transport with a PKI URL builds a client", func(t *testing.T) {
		got := BuildPKIClient(config.Config{LinkkeysTransport: "http", LinkkeysPKIURL: "https://rp.example"})
		require.NotNil(t, got)
		require.IsType(t, &linkkeys.Client{}, got)
	})
	t.Run("tcp transport with no domain or addr is unconfigured", func(t *testing.T) {
		require.Nil(t, BuildPKIClient(config.Config{LinkkeysTransport: "tcp"}))
	})
	t.Run("default (empty) transport behaves like http", func(t *testing.T) {
		require.Nil(t, BuildPKIClient(config.Config{}))
	})
}

// --- BeginLogin / CompleteLogin flow (via a fake PKIClient; no store/DB) ---

type fakePKI struct {
	signRequestFn     func(callbackURL, nonce string, claims linkkeys.ClaimRequest) (string, error)
	decryptTokenFn    func(string) (string, error)
	verifyAssertionFn func(string, string) (*linkkeys.Assertion, error)
}

func (f *fakePKI) SignRequest(callbackURL, nonce string, claims linkkeys.ClaimRequest) (string, error) {
	return f.signRequestFn(callbackURL, nonce, claims)
}
func (f *fakePKI) DecryptToken(tok string) (string, error) { return f.decryptTokenFn(tok) }
func (f *fakePKI) VerifyAssertion(signed, domain string) (*linkkeys.Assertion, error) {
	return f.verifyAssertionFn(signed, domain)
}

type fakeRules struct {
	deny   []store.DenyRule
	claims []store.ClaimRule
}

func (f fakeRules) IsDenied(_ context.Context, domain, userID string) (bool, error) {
	return store.AnyDenies(f.deny, domain, userID), nil
}
func (f fakeRules) ListClaimRules(context.Context) ([]store.ClaimRule, error) { return f.claims, nil }

func TestBeginLogin(t *testing.T) {
	dns := map[string]string{
		"_linkkeys.friends.example":      "v=lk1 fp=aa",
		"_linkkeys_apis.friends.example": "v=lk1 tcp=id.friends.example https=id.friends.example/lk",
		"_linkkeys.down.example":         "",
	}
	opts := LoginOptions{
		IDPDomain: "idp.example", IDPURL: "https://login.idp.example", NonceSecret: []byte("secret"),
		LookupTXT: func(name string) ([]string, error) {
			txt, ok := dns[name]
			if !ok {
				return nil, &net.DNSError{Name: name, IsNotFound: true}
			}
			if txt == "" {
				return nil, &net.DNSError{Name: name, IsTimeout: true}
			}
			return []string{txt}, nil
		},
	}
	begin := func(domain string, rules fakeRules, pki PKIClient) (csil.BeginLoginResponse, error) {
		svc := &authService{store: rules, pki: pki, opts: opts, callbackURL: "https://app/callback"}
		return svc.BeginLogin(context.Background(), csil.BeginLoginRequest{Domain: domain})
	}
	signs := func(sign func(callbackURL, nonce string, claims linkkeys.ClaimRequest)) PKIClient {
		return &fakePKI{signRequestFn: func(callbackURL, nonce string, claims linkkeys.ClaimRequest) (string, error) {
			sign(callbackURL, nonce, claims)
			return "signed-request-blob", nil
		}}
	}

	for _, domain := range []string{"", "localhost", "a b.example", "evil.example/path", "user@friends.example"} {
		t.Run("rejects the malformed domain "+domain, func(t *testing.T) {
			_, err := begin(domain, fakeRules{}, &fakePKI{})
			requireAppErrCode(t, err, CodeValidation)
		})
	}
	t.Run("rejects a domain without linkkeys records", func(t *testing.T) {
		_, err := begin("nothing.example", fakeRules{}, &fakePKI{})
		requireAppErrCode(t, err, CodeValidation)
	})
	t.Run("a DNS failure is not the user's mistake", func(t *testing.T) {
		_, err := begin("down.example", fakeRules{}, &fakePKI{})
		requireAppErrCode(t, err, CodeInternal)
	})
	t.Run("returns Internal when the PKI client is unconfigured", func(t *testing.T) {
		_, err := begin("idp.example", fakeRules{}, nil)
		requireAppErrCode(t, err, CodeInternal)
	})
	t.Run("rejects a denied domain before the redirect", func(t *testing.T) {
		_, err := begin("Friends.example", fakeRules{deny: []store.DenyRule{{Pattern: "friends.example"}}}, &fakePKI{})
		requireAppErrCode(t, err, CodeForbidden)
	})

	t.Run("sends any domain to its own IDP, with a nonce for that domain", func(t *testing.T) {
		for domain, target := range map[string]string{
			"Friends.example": "https://id.friends.example/lk/auth/authorize",
			"idp.example":     "https://login.idp.example/auth/authorize",
		} {
			var gotNonce, gotCallback string
			resp, err := begin(domain, fakeRules{}, signs(func(callbackURL, nonce string, claims linkkeys.ClaimRequest) {
				gotCallback, gotNonce = callbackURL, nonce
				require.Equal(t, linkkeys.ClaimRequest{Optional: []string{"handle", "display_name"}}, claims)
			}))
			require.NoError(t, err)
			require.Equal(t, target, resp.RedirectUrl)
			require.Equal(t, "signed-request-blob", *resp.SignedRequest)
			lower := strings.ToLower(domain)
			require.Equal(t, "https://app/callback?domain="+lower, gotCallback)
			require.NoError(t, linkkeys.VerifyNonce(opts.NonceSecret, gotNonce, lower))
			require.Error(t, linkkeys.VerifyNonce(opts.NonceSecret, gotNonce, "other.example"))
		}
	})
	t.Run("requires the claims that have a rule", func(t *testing.T) {
		rules := fakeRules{claims: []store.ClaimRule{{ClaimType: "email"}, {ClaimType: "handle"}}}
		_, err := begin("friends.example", rules, signs(func(_, _ string, claims linkkeys.ClaimRequest) {
			require.Equal(t, linkkeys.ClaimRequest{Required: []string{"email", "handle"}, Optional: []string{"display_name"}}, claims)
		}))
		require.NoError(t, err)
	})
	t.Run("wraps an RP sign-request failure as Internal", func(t *testing.T) {
		pki := &fakePKI{signRequestFn: func(string, string, linkkeys.ClaimRequest) (string, error) { return "", errors.New("rp unreachable") }}
		_, err := begin("idp.example", fakeRules{}, pki)
		requireAppErrCode(t, err, CodeInternal)
	})
}

func TestClaimRuleMet(t *testing.T) {
	yes := "true"
	home := store.ClaimRule{ClaimType: "email", TrustHomeDomain: true}
	age := store.ClaimRule{ClaimType: "age_over_21", ExpectedValue: &yes, TrustedSigners: store.StringArray{"gov.example"}}
	claim := func(claimType, value string, signers ...string) []linkkeys.VerifiedClaim {
		return []linkkeys.VerifiedClaim{{Type: claimType, Value: value, Signers: signers}}
	}
	for name, tc := range map[string]struct {
		rule   store.ClaimRule
		claims []linkkeys.VerifiedClaim
		want   bool
	}{
		"home domain signed":              {home, claim("email", "a@b.example", "me.example"), true},
		"another domain signed":           {home, claim("email", "a@b.example", "evil.example"), false},
		"no valid signature":              {home, claim("email", "a@b.example"), false},
		"no claim":                        {home, nil, false},
		"trusted signer, expected value":  {age, claim("age_over_21", "true", "me.example", "gov.example"), true},
		"trusted signer, other value":     {age, claim("age_over_21", "false", "gov.example"), false},
		"home domain is not trusted here": {age, claim("age_over_21", "true", "me.example"), false},
		"other claim type":                {age, claim("age_over_18", "true", "gov.example"), false},
		"value and signer from different claims": {age, append(
			claim("age_over_21", "true", "me.example"), claim("age_over_21", "false", "gov.example")...), false},
	} {
		t.Run(name, func(t *testing.T) { require.Equal(t, tc.want, claimRuleMet(tc.rule, "me.example", tc.claims)) })
	}
}

func requireAppErrCode(t *testing.T, err error, want uint64) {
	t.Helper()
	require.Error(t, err)
	var appErr *AppError
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, want, appErr.Code)
}
