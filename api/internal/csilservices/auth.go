package csilservices

import (
	"context"
	"errors"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/catalystcommunity/firepit/api/internal/config"
	"github.com/catalystcommunity/firepit/api/internal/csil"
	"github.com/catalystcommunity/firepit/api/internal/linkkeys"
	"github.com/catalystcommunity/firepit/api/internal/reqctx"
	"github.com/catalystcommunity/firepit/api/internal/store"
)

// AuthService implements the linkkeys login flow. Its two entry points must
// use the same RP settings and nonce settings:
//
//   - authService.BeginLogin below (the CSIL op: sign-request, mint the
//     self-verifying login nonce, return the IDP form target and fields).
//   - CompleteLogin (called from the one HTTP-native, non-CSIL route this
//     flow needs: server/authcallback.go's POST /auth/callback — the IDP
//     sends the browser there with a form, which can't be a CSIL-RPC call).
//
// Both use BuildPKIClient and NewLoginOptions.
//
// # Why no cookie carries the login nonce
//
// A CSIL service method cannot set an HTTP response cookie. The signed
// request therefore carries an HMAC-protected nonce with an expiry. This
// proves that the callback belongs to this login flow without server-side
// nonce state.
type authService struct {
	store       loginRules
	pki         PKIClient
	opts        LoginOptions
	callbackURL string
	sessions    interface {
		DeleteSession(ctx context.Context, tokenHash string) error
	}
}

// loginRules is the part of the store that BeginLogin reads.
type loginRules interface {
	IsDenied(ctx context.Context, domain, userID string) (bool, error)
	ListClaimRules(ctx context.Context) ([]store.ClaimRule, error)
}

// PKIClient is the subset of linkkeys.Client/linkkeys.TCPClient the auth flow
// uses. Kept as an interface (rather than depending on a concrete type) so
// tests can inject a fake/mock RP without a live sidecar.
type PKIClient interface {
	SignRequest(callbackURL, nonce string, claims linkkeys.ClaimRequest) (string, error)
	DecryptToken(encryptedToken string) (string, error)
	VerifyAssertion(signedAssertion, expectedDomain string) (*linkkeys.Assertion, error)
}

// UserInfoFetcher is an optional capability a PKIClient may implement to
// redeem a verified assertion for the full linkkeys UserInfo (display name +
// released claims) — richer than the assertion itself. linkkeys.TCPClient
// implements it; linkkeys.Client (the legacy HTTP shim) does not. Without
// claim rules, a failed fetch does not stop a login: the names then come from
// the assertion. With claim rules, it does.
type UserInfoFetcher interface {
	FetchUserInfo(token, domain, apiBase string) (*linkkeys.UserInfo, error)
}

// ClaimVerifier is an optional capability a PKIClient may implement to check
// who signed a claim. Claim rules need it.
type ClaimVerifier interface {
	VerifyClaims(domain, userID string, claims []linkkeys.Claim) ([]linkkeys.VerifiedClaim, error)
}

// LoginOptions is the small bundle of config both halves of the login flow
// need beyond the store/PKI client, so BeginLogin and CompleteLogin build
// identical dependencies from the same config.Config.
type LoginOptions struct {
	// IDPDomain and IDPURL replace the DNS lookup for one identity domain,
	// for an IDP whose DNS records point elsewhere (local development, for
	// example). They do not limit who can sign in.
	IDPDomain string
	IDPURL    string
	// LookupTXT is the DNS lookup for every other domain.
	LookupTXT linkkeys.TXTLookup
	// RPDomain is firepit's own relying-party identity, checked against the
	// assertion's `audience` claim. Empty disables the check.
	RPDomain string
	// NonceSecret HMAC-signs/verifies the self-verifying login nonce (see
	// the package doc comment above and api/internal/linkkeys/nonce.go).
	NonceSecret []byte
	// SessionTTL is how long a freshly minted session cookie is valid.
	SessionTTL time.Duration
}

// NewLoginOptions builds LoginOptions from cfg — the one place both
// NewAuthService and server/authcallback.go's CompleteLogin call read
// config.Config into the values the login flow actually needs.
func NewLoginOptions(cfg config.Config) LoginOptions {
	return LoginOptions{
		IDPDomain:   strings.ToLower(cfg.LinkkeysIDPDomain),
		IDPURL:      strings.TrimRight(cfg.LinkkeysIDPURL, "/"),
		LookupTXT:   net.LookupTXT,
		RPDomain:    cfg.LinkkeysRPDomain(),
		NonceSecret: []byte(cfg.SessionNonceSecret),
		SessionTTL:  store.DefaultSessionTTL,
	}
}

// browserBase returns the https base of the identity provider for domain.
func (o LoginOptions) browserBase(domain string) (string, error) {
	if o.IDPURL != "" && domain == o.IDPDomain {
		return o.IDPURL, nil
	}
	return linkkeys.ResolveBrowserBase(o.LookupTXT, domain)
}

// BuildPKIClient constructs the linkkeys RP client for cfg's configured
// transport, or nil if that transport is unconfigured. "tcp" speaks
// canonical CSIL-RPC over TCP (linkkeys.TCPClient, additionally satisfying
// UserInfoFetcher); "http" (default) speaks the legacy JSON PKI sidecar
// (linkkeys.Client). Both satisfy PKIClient. Exported so
// server/authcallback.go's /auth/callback builds the identical client
// NewAuthService's BeginLogin uses, without duplicating this selection
// logic (mirrors longhouse's cmd/serve.go buildPKIClient, relocated here
// since firepit has no equivalent per-binary wiring file for it to live in
// without duplicating imports across cmd/ and server/).
func BuildPKIClient(cfg config.Config) PKIClient {
	switch strings.ToLower(cfg.LinkkeysTransport) {
	case "tcp":
		if cfg.LinkkeysRPDomain() == "" && cfg.LinkkeysTCPAddr == "" {
			return nil
		}
		var fps []string
		if cfg.LinkkeysTCPFingerprints != "" {
			fps = strings.Split(cfg.LinkkeysTCPFingerprints, ",")
		}
		c, err := linkkeys.NewTCPClient(linkkeys.TCPConfig{
			Domain:       cfg.LinkkeysRPDomain(),
			APIKey:       cfg.LinkkeysPKIAPIKey,
			Addr:         cfg.LinkkeysTCPAddr,
			Fingerprints: fps,
		})
		if err != nil {
			log.WithError(err).Error("linkkeys tcp transport init failed; login will fail")
			return nil
		}
		return c
	default: // "http"
		if cfg.LinkkeysPKIURL == "" {
			return nil
		}
		return linkkeys.New(cfg.LinkkeysPKIURL, cfg.LinkkeysPKIAPIKey, cfg.LinkkeysPKIAllowInvalidCerts)
	}
}

// NewAuthService constructs the AuthService implementation.
func NewAuthService(st *store.Store, cfg config.Config) csil.AuthService {
	return &authService{
		store:       st,
		pki:         BuildPKIClient(cfg),
		opts:        NewLoginOptions(cfg),
		callbackURL: cfg.AppCallbackURL,
		sessions:    st,
	}
}

// CallbackDomainParam is the query parameter of the callback URL that carries
// the identity domain of the login. The RP signs the URL, and the IDP keeps
// the query. The value is only a hint about whose keys to check: the
// assertion must verify against that domain, name it, and hold a nonce that
// was made for it.
const CallbackDomainParam = "domain"

// BeginLogin starts a login: mints a self-verifying nonce, asks the RP to
// sign an auth request bound to it, and returns the IDP URL the SPA should
// send the browser to next (PLANDOC.md §3). Any linkkeys domain is accepted
// unless a deny rule matches the whole domain; CompleteLogin applies the
// other rules, because only then is the person known. The signed request is a
// form field, not a query parameter: post-quantum signatures are too large
// for a URL.
func (s *authService) BeginLogin(ctx context.Context, req csil.BeginLoginRequest) (csil.BeginLoginResponse, error) {
	if s.pki == nil {
		return csil.BeginLoginResponse{}, Internal("linkkeys RP is not configured")
	}
	if err := req.Validate(); err != nil {
		return csil.BeginLoginResponse{}, Validation("domain", err.Error())
	}
	domain, err := linkkeys.NormalizeDomain(req.Domain)
	if err != nil {
		return csil.BeginLoginResponse{}, Validation("domain", "enter a linkkeys domain, for example example.com")
	}
	callback, err := url.Parse(s.callbackURL)
	if err != nil || s.callbackURL == "" {
		return csil.BeginLoginResponse{}, Internal("auth callback URL is not configured")
	}

	denied, err := s.store.IsDenied(ctx, domain, "")
	if err != nil {
		return csil.BeginLoginResponse{}, err
	}
	if denied {
		return csil.BeginLoginResponse{}, Forbidden(deniedMessage)
	}
	rules, err := s.store.ListClaimRules(ctx)
	if err != nil {
		return csil.BeginLoginResponse{}, err
	}

	base, err := s.opts.browserBase(domain)
	if errors.Is(err, linkkeys.ErrNotLinkkeysDomain) {
		return csil.BeginLoginResponse{}, Validation("domain", domain+" is not set up for linkkeys sign-in")
	}
	if err != nil {
		log.WithError(err).Warn("begin-login: DNS lookup failed")
		return csil.BeginLoginResponse{}, Internal("could not look up " + domain + "; try again")
	}

	query := callback.Query()
	query.Set(CallbackDomainParam, domain)
	callback.RawQuery = query.Encode()
	nonce := linkkeys.MintNonce(s.opts.NonceSecret, domain)
	signedRequest, err := s.pki.SignRequest(callback.String(), nonce, requestedClaims(rules))
	if err != nil {
		log.WithError(err).Error("begin-login: RP sign-request failed")
		return csil.BeginLoginResponse{}, Internal("could not reach identity service")
	}

	return csil.BeginLoginResponse{
		RedirectUrl:   base + "/auth/authorize",
		SignedRequest: &signedRequest,
	}, nil
}

// Logout deletes exactly the session the caller's cookie names (never every
// session belonging to that user. Logout has no ServiceError arm, so it logs
// and suppresses a delete error.
func (s *authService) Logout(ctx context.Context, _ csil.Empty) (csil.Empty, error) {
	if sess, ok := reqctx.Session(ctx); ok {
		if err := s.sessions.DeleteSession(ctx, sess.TokenHash); err != nil {
			log.WithError(err).Warn("logout: session delete failed (still reporting success)")
		}
	}
	return csil.Empty{}, nil
}

// Whoami reflects the caller's own profile from the session middleware's
// resolved user (api/internal/server/session.go, via api/internal/reqctx).
func (s *authService) Whoami(ctx context.Context, _ csil.Empty) (csil.UserProfile, error) {
	user, ok := reqctx.User(ctx)
	if !ok {
		return csil.UserProfile{}, Unauthenticated("no active session")
	}
	return profileToWire(user), nil
}

func profileToWire(user *store.User) csil.UserProfile {
	return csil.UserProfile{
		Id:             csil.UserID(user.ID),
		LinkkeysDomain: user.LinkkeysDomain,
		Handle:         user.Handle,
		DisplayName:    user.DisplayName,
		Kind:           csil.UserKind(user.Kind),
		Roles:          append([]string{}, user.Roles...),
		CreatedAt:      user.CreatedAt,
	}
}

// CompleteLoginResult is what a successful /auth/callback round-trip
// produces.
type CompleteLoginResult struct {
	User     *store.User
	Session  *store.Session
	RawToken string
}

// CompleteLogin runs the second half of the linkkeys login flow — the first
// half is authService.BeginLogin above. domain is the CallbackDomainParam of
// the callback. Call sequence (PLANDOC.md §3, §5): decrypt-token ->
// verify-assertion (domain, nonce, audience, expiry) -> deny rules ->
// userinfo-fetch -> claim rules -> upsert users row -> mint a session.
//
// Returns an *AppError for every EXPECTED failure (bad/expired token, nonce
// rejected, domain/audience mismatch, expired assertion, a rule that refuses
// the person) so server/authcallback.go can map it to a meaningful HTTP
// status; a non-*AppError return means an unexpected failure (store/DB error).
func CompleteLogin(ctx context.Context, st *store.Store, pki PKIClient, opts LoginOptions, domain, encryptedToken string) (*CompleteLoginResult, error) {
	if pki == nil {
		return nil, Internal("linkkeys RP is not configured")
	}
	if strings.TrimSpace(encryptedToken) == "" {
		return nil, Validation("encrypted_token", "encrypted_token is required")
	}
	domain, err := linkkeys.NormalizeDomain(domain)
	if err != nil {
		return nil, Validation(CallbackDomainParam, "the callback does not name a linkkeys domain")
	}

	signedAssertion, err := pki.DecryptToken(encryptedToken)
	if err != nil {
		log.WithError(err).Warn("auth callback: RP decrypt-token failed")
		return nil, Internal("could not decrypt token")
	}

	assertion, err := pki.VerifyAssertion(signedAssertion, domain)
	if err != nil {
		log.WithError(err).Info("auth callback: assertion verification failed")
		return nil, Unauthenticated("assertion verification failed")
	}

	// The RP checks the signature against the keys of domain, but it does not
	// compare the domain that the assertion names.
	if !strings.EqualFold(assertion.Domain, domain) {
		log.WithFields(log.Fields{"domain": assertion.Domain}).Info("auth callback: assertion from unexpected domain")
		return nil, Unauthenticated("assertion from unexpected domain")
	}
	if assertion.UserID == "" {
		return nil, Unauthenticated("assertion names no user")
	}
	if assertion.Audience != "" && opts.RPDomain != "" && assertion.Audience != opts.RPDomain {
		log.WithFields(log.Fields{"audience": assertion.Audience}).Info("auth callback: assertion audience mismatch")
		return nil, Unauthenticated("assertion audience mismatch")
	}
	if err := linkkeys.VerifyNonce(opts.NonceSecret, assertion.Nonce, domain); err != nil {
		log.WithError(err).Info("auth callback: nonce rejected")
		return nil, Unauthenticated("login nonce invalid or expired")
	}
	if expired, err := assertionExpired(assertion); err != nil {
		return nil, Unauthenticated("assertion has a malformed expiry")
	} else if expired {
		return nil, Unauthenticated("assertion has expired")
	}

	denied, err := st.IsDenied(ctx, domain, assertion.UserID)
	if err != nil {
		return nil, err
	}
	if denied {
		log.WithFields(log.Fields{"domain": domain, "linkkeys_user_id": assertion.UserID}).Info("auth callback: a deny rule refused the login")
		return nil, Forbidden(deniedMessage)
	}

	info, infoErr := fetchUserInfo(pki, opts, signedAssertion, domain, assertion)
	if err := checkClaimRules(ctx, st, pki, domain, assertion.UserID, info, infoErr); err != nil {
		return nil, err
	}
	claims := claimValues(info)
	displayName := resolveDisplayName(claims, assertion)
	baseHandle := deriveHandleCandidate(claims, assertion)

	user, err := st.UpsertUser(ctx, domain, assertion.UserID, baseHandle, displayName)
	if err != nil {
		log.WithError(err).Error("auth callback: user upsert failed")
		return nil, err
	}

	sess, rawToken, err := st.CreateSession(ctx, user.ID, opts.SessionTTL)
	if err != nil {
		log.WithError(err).Error("auth callback: session mint failed")
		return nil, err
	}

	return &CompleteLoginResult{User: user, Session: sess, RawToken: rawToken}, nil
}

// assertionExpired parses the assertion's own expires_at (RFC3339, set by
// the IDP — distinct from the login nonce's independent, shorter-lived
// embedded expiry checked just before this) and reports whether it's in the
// past. An empty ExpiresAt (only ever seen from a misbehaving or
// intentionally-lenient test RP) is treated as "not expired" — the field is
// optional on the wire (linkkeys.Assertion has no `omitempty`-defeating
// requirement here), so its absence isn't itself a failure.
func assertionExpired(a *linkkeys.Assertion) (bool, error) {
	if a.ExpiresAt == "" {
		return false, nil
	}
	expiresAt, err := time.Parse(time.RFC3339, a.ExpiresAt)
	if err != nil {
		return false, err
	}
	return time.Now().UTC().After(expiresAt), nil
}

// fetchUserInfo redeems a verified assertion for the claims that the user's
// consent and the IDP's policy released to us. The caller decides whether a
// failure matters.
func fetchUserInfo(pki PKIClient, opts LoginOptions, token, domain string, a *linkkeys.Assertion) (*linkkeys.UserInfo, error) {
	fetcher, ok := pki.(UserInfoFetcher)
	if !ok {
		return nil, errors.New("the linkkeys transport cannot fetch user info")
	}
	base, err := opts.browserBase(domain)
	if err != nil {
		return nil, err
	}
	info, err := fetcher.FetchUserInfo(token, domain, base)
	if err != nil {
		log.WithError(err).Info("auth: userinfo-fetch failed")
		return nil, err
	}
	if info == nil || info.UserID != a.UserID || !strings.EqualFold(info.Domain, domain) {
		return nil, errors.New("user info is about another identity")
	}
	return info, nil
}

// claimValues flattens info into claim_type -> value, or nil without info.
func claimValues(info *linkkeys.UserInfo) map[string]string {
	claims := info.ClaimValues()
	if info != nil && info.DisplayName != "" && claims["display_name"] == "" {
		if claims == nil {
			claims = make(map[string]string, 1)
		}
		claims["display_name"] = info.DisplayName
	}
	return claims
}

// resolveDisplayName prefers a released display_name claim, falling back to
// the assertion's own display name when none was granted.
func resolveDisplayName(claims map[string]string, a *linkkeys.Assertion) string {
	if v, ok := claims["display_name"]; ok && v != "" {
		return v
	}
	return a.DisplayName
}

// handleSlugPattern matches the characters a derived handle is allowed to
// keep; everything else is dropped before collapsing/trimming. Mirrors the
// board slug convention (csil/types/boards.csil) but without the length cap
// applied here — UpsertUser's collision suffixing may extend it a little,
// and a hard cap on top of that is left to a future validation pass if it
// turns out to matter.
var handleSlugPattern = regexp.MustCompile(`[^a-z0-9]+`)

// deriveHandleCandidate builds the base (pre-collision-resolution) handle
// for a brand new user from the strongest available identity signal, in
// order: a released `handle` claim, then a released or assertion-carried
// display name (slugified), then the raw linkkeys user id (slugified). Falls
// back to the literal "user" if every signal strips to nothing (e.g. a
// display name that's 100% emoji) so UpsertUser never has to insert an empty
// handle. See store.UpsertUser's doc comment for what happens next
// (collision resolution) — this function only picks the starting point.
func deriveHandleCandidate(claims map[string]string, a *linkkeys.Assertion) string {
	if v, ok := claims["handle"]; ok {
		if slug := slugify(v); slug != "" {
			return slug
		}
	}
	if v, ok := claims["display_name"]; ok {
		if slug := slugify(v); slug != "" {
			return slug
		}
	}
	if a.DisplayName != "" {
		if slug := slugify(a.DisplayName); slug != "" {
			return slug
		}
	}
	if slug := slugify(a.UserID); slug != "" {
		return slug
	}
	return "user"
}

// slugify lowercases s, replaces every run of non-[a-z0-9] characters with a
// single hyphen, and trims leading/trailing hyphens.
func slugify(s string) string {
	lowered := strings.ToLower(s)
	slug := handleSlugPattern.ReplaceAllString(lowered, "-")
	return strings.Trim(slug, "-")
}

// "Who is the caller" during Whoami/Logout above comes from
// api/internal/reqctx (reqctx.User / reqctx.Session), not a context key
// owned by this file: api/internal/server/dispatch.go already imports
// csilservices (for *AppError), so csilservices importing server back for a
// CurrentUser-style helper would be a compile-time cycle. reqctx is the
// shared, dependency-free package both sides depend on instead — see its
// package doc comment for the full rationale. server/session.go's
// sessionMiddleware calls reqctx.WithUser/WithSession after resolving the
// cookie; server.CurrentUser forwards to reqctx.User for any caller that
// already used that name.
