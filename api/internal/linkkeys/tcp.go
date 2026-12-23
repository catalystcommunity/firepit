// CSIL-RPC/TCP transport for the linkkeys RP service.
//
// This is the non-browser path: instead of POSTing JSON to an HTTP RP PKI
// sidecar (see client.go), we dial linkkeys' canonical CSIL-RPC endpoint over
// TCP+TLS. It implements the same csilservices.PKIClient surface
// (SignRequest/DecryptToken/VerifyAssertion) so the auth service is
// transport-agnostic, plus the userinfo-fetch op (FetchUserInfo) the HTTP
// shim never exposed.
//
// The official linkkeys Go SDK owns the wire format and server
// authentication. The TLS certificate is a throwaway and carries no trust.
// The server instead signs the TLS exporter value with one of its domain
// keys (the "channel binding"), and the SDK checks that key against the
// domain's DNS-published fingerprints before it sends a request.
package linkkeys

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	regularrp "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go"
	rpapi "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go/generated"
)

// DefaultTCPPort is linkkeys' default CSIL-RPC/TCP port (liblinkkeys::dns::
// DEFAULT_TCP_PORT). Used when a discovered or configured endpoint omits one.
const DefaultTCPPort = "4987"

const defaultRequestTimeout = 15 * time.Second

// TCPConfig configures a TCPClient. Addr and Fingerprints are optional: when
// empty they are discovered from DNS off Domain via the _linkkeys_apis /
// _linkkeys TXT records linkkeys publishes.
type TCPConfig struct {
	Domain         string        // domain the server must prove; DNS discovery root
	APIKey         string        // RP API key, presented in the envelope auth field
	Addr           string        // optional host:port override (else DNS-discovered)
	Fingerprints   []string      // optional pinned domain signing key fingerprints (else DNS-discovered)
	RequestTimeout time.Duration // bounds one complete call; default 15s
}

// TCPClient speaks CSIL-RPC to linkkeys' Rp service over TCP+TLS. It is safe
// for concurrent use: each call opens, uses, and closes its own connection.
type TCPClient struct {
	cfg TCPConfig
	// lookupTXT is net.LookupTXT, replaced in tests.
	lookupTXT func(string) ([]string, error)
}

// UserInfo is linkkeys' Rp.userinfo-fetch / Identity UserInfo response: the
// identity plus the claims released for this RP. Richer than an assertion,
// which only carries a display name.
type UserInfo struct {
	UserID      string
	Domain      string
	DisplayName string
	Claims      []Claim
}

// Claim is one released claim. The value is only what the identity provider
// sent; use VerifyClaims to learn who signed it.
type Claim struct {
	ClaimID    string
	ClaimType  string
	ClaimValue []byte
	signed     rpapi.Claim // the claim as received, with its signatures
}

// VerifiedClaim is a current claim and the domains whose signatures on it are
// valid. A domain with a bad signature is not in Signers.
type VerifiedClaim struct {
	Type    string
	Value   string
	Signers []string
}

// ClaimValues flattens the released claims into a claim_type → value map. Claim
// values are opaque bytes on the wire; the well-known identity claims
// (display_name, email, avatar_url, handle, website, ...) are UTF-8 text, so we
// expose them as strings. Returns nil when no claims were released. The linkkeys
// server already scopes Claims to the authorized set, so every entry here is one
// the user/policy actually granted.
func (u *UserInfo) ClaimValues() map[string]string {
	if u == nil || len(u.Claims) == 0 {
		return nil
	}
	out := make(map[string]string, len(u.Claims))
	for _, c := range u.Claims {
		if c.ClaimType == "" {
			continue
		}
		out[c.ClaimType] = string(c.ClaimValue)
	}
	return out
}

// NewTCPClient validates cfg and builds a TCPClient. It does no network I/O.
// An endpoint or fingerprint set that cfg does not supply is discovered from
// DNS on each call, so a long-lived client follows a domain key rotation
// (logins are infrequent, and the system resolver caches the records).
func NewTCPClient(cfg TCPConfig) (*TCPClient, error) {
	cfg.Addr = strings.TrimSpace(cfg.Addr)
	cfg.Fingerprints = normalizeFingerprints(cfg.Fingerprints)
	if cfg.Domain == "" && (cfg.Addr == "" || len(cfg.Fingerprints) == 0) {
		return nil, errors.New("linkkeys tcp: a domain is required to discover the endpoint or fingerprints")
	}
	if cfg.Addr != "" {
		cfg.Addr = ensurePort(cfg.Addr, DefaultTCPPort)
		if _, _, err := net.SplitHostPort(cfg.Addr); err != nil {
			return nil, fmt.Errorf("linkkeys tcp: bad addr %q: %w", cfg.Addr, err)
		}
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRequestTimeout
	}
	return &TCPClient{cfg: cfg, lookupTXT: net.LookupTXT}, nil
}

// rp builds the generated Rp client for one call.
func (c *TCPClient) rp() (*rpapi.RpClient, error) {
	transport, err := c.transport()
	if err != nil {
		return nil, err
	}
	return rpapi.NewRpClient(transport), nil
}

// transport builds the authenticated transport for one call.
func (c *TCPClient) transport() (*regularrp.PinnedRpcTransport, error) {
	addr, fingerprints := c.cfg.Addr, c.cfg.Fingerprints
	var err error
	if addr == "" {
		if addr, err = c.discoverEndpoint(); err != nil {
			return nil, fmt.Errorf("linkkeys tcp: endpoint discovery for %q: %w", c.cfg.Domain, err)
		}
		addr = ensurePort(addr, DefaultTCPPort)
	}
	if len(fingerprints) == 0 {
		if fingerprints, err = c.discoverFingerprints(); err != nil {
			return nil, fmt.Errorf("linkkeys tcp: fingerprint discovery for %q: %w", c.cfg.Domain, err)
		}
	}
	transport, err := regularrp.NewPinnedRpcTransport(regularrp.PinnedRpcTransportOptions{
		TCPAddress:     addr,
		Fingerprints:   fingerprints,
		Domain:         c.cfg.Domain,
		APIKey:         c.cfg.APIKey,
		RequestTimeout: c.cfg.RequestTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("linkkeys tcp: %w", err)
	}
	return transport, nil
}

// callError names the failed operation and shows the RP's own refusal text.
func callError(op string, err error) error {
	var refusal *rpapi.RPCApplicationError[rpapi.RpError]
	if errors.As(err, &refusal) {
		return fmt.Errorf("linkkeys tcp: Rp/%s: RP error %d: %s", op, refusal.Value.Code, refusal.Value.Message)
	}
	return fmt.Errorf("linkkeys tcp: Rp/%s: %w", op, err)
}

// SignRequest asks the RP to sign an AuthRequest bound to callbackURL + nonce.
// LinkKeys takes the application identity from the authenticated account. The
// consent screen of the user's identity provider shows the claim types.
func (c *TCPClient) SignRequest(callbackURL, nonce string, claims ClaimRequest) (string, error) {
	rp, err := c.rp()
	if err != nil {
		return "", err
	}
	out, err := rp.SignRequest(context.Background(), rpapi.RpSignRequest{
		CallbackUrl: callbackURL,
		Nonce:       nonce,
		RequestedClaims: &rpapi.ClaimRequest{
			Required: requestedClaims(claims.Required),
			Optional: requestedClaims(claims.Optional),
		},
	})
	if err != nil {
		return "", callError("sign-request", err)
	}
	return out.SignedRequest, nil
}

func requestedClaims(types []string) []rpapi.RequestedClaim {
	out := make([]rpapi.RequestedClaim, 0, len(types))
	for _, t := range types {
		// The datatype is advice for the consent screen only.
		datatype := rpapi.ClaimValueTypeText
		switch {
		case t == "email":
			datatype = rpapi.ClaimValueTypeEmail
		case strings.HasSuffix(t, "_verified"), strings.HasPrefix(t, "age_over_"):
			datatype = rpapi.ClaimValueTypeBool
		}
		out = append(out, rpapi.RequestedClaim{ClaimType: t, Datatype: datatype})
	}
	return out
}

// DecryptToken decrypts the encrypted_token the IDP returns to the callback.
// The result is signed but not yet verified — callers VerifyAssertion it next.
func (c *TCPClient) DecryptToken(encryptedToken string) (string, error) {
	rp, err := c.rp()
	if err != nil {
		return "", err
	}
	out, err := rp.DecryptToken(context.Background(), rpapi.RpDecryptRequest{EncryptedToken: encryptedToken})
	if err != nil {
		return "", callError("decrypt-token", err)
	}
	return out.SignedAssertion, nil
}

// VerifyAssertion verifies a signed assertion against expectedDomain's keys and
// returns the inner assertion fields when the signature checks out.
func (c *TCPClient) VerifyAssertion(signedAssertion, expectedDomain string) (*Assertion, error) {
	rp, err := c.rp()
	if err != nil {
		return nil, err
	}
	out, err := rp.VerifyAssertion(context.Background(), rpapi.RpVerifyRequest{SignedAssertion: signedAssertion, ExpectedDomain: expectedDomain})
	if err != nil {
		return nil, callError("verify-assertion", err)
	}
	if !out.Verified {
		return nil, errors.New("linkkeys: assertion rejected by RP")
	}
	a := out.Assertion
	assertion := &Assertion{
		UserID:           a.UserId,
		Domain:           a.Domain,
		Audience:         a.Audience,
		Nonce:            a.Nonce,
		IssuedAt:         a.IssuedAt.UTC().Format(time.RFC3339),
		ExpiresAt:        a.ExpiresAt.UTC().Format(time.RFC3339),
		AuthorizedClaims: a.AuthorizedClaims,
	}
	if a.DisplayName != nil {
		assertion.DisplayName = *a.DisplayName
	}
	return assertion, nil
}

// FetchUserInfo redeems a signed assertion token for the full UserInfo (display
// name + released claims). domain is the user's identity domain (the assertion
// domain); it lets linkkeys resolve the home IDP's tcp endpoint. apiBase is the
// https base of that same IDP: the RP compares it with its own host to find out
// if it is the IDP itself. The RP proves its own domain to the IDP — we only
// present our API key.
func (c *TCPClient) FetchUserInfo(token, domain, apiBase string) (*UserInfo, error) {
	rp, err := c.rp()
	if err != nil {
		return nil, err
	}
	out, err := rp.UserinfoFetch(context.Background(), rpapi.RpUserInfoRequest{Token: token, ApiBase: apiBase, Domain: domain})
	if err != nil {
		return nil, callError("userinfo-fetch", err)
	}
	info := &UserInfo{UserID: out.UserId, Domain: out.Domain, DisplayName: out.DisplayName}
	for _, claim := range out.Claims {
		info.Claims = append(info.Claims, Claim{ClaimID: claim.ClaimId, ClaimType: claim.ClaimType, ClaimValue: claim.ClaimValue, signed: claim})
	}
	return info, nil
}

// VerifyClaims asks the RP to check the signatures on claims about
// userID@domain (take both from the verified assertion). It returns only the
// claims that are current, each with the domains that validly signed it.
func (c *TCPClient) VerifyClaims(domain, userID string, claims []Claim) ([]VerifiedClaim, error) {
	if len(claims) == 0 {
		return nil, nil
	}
	transport, err := c.transport()
	if err != nil {
		return nil, err
	}
	signed := make([]rpapi.Claim, len(claims))
	for i, claim := range claims {
		signed[i] = claim.signed
	}
	checks, err := regularrp.VerifyClaims(context.Background(), transport, domain, userID, signed)
	if err != nil {
		return nil, callError("verify-claims", err)
	}
	var out []VerifiedClaim
	for i, check := range checks {
		if check.ClaimStatus != rpapi.ClaimCheckStatusValid {
			continue
		}
		verified := VerifiedClaim{Type: signed[i].ClaimType, Value: string(signed[i].ClaimValue)}
		for _, signer := range check.SigningDomains {
			if signer.Status == rpapi.ClaimCheckStatusValid {
				verified.Signers = append(verified.Signers, strings.ToLower(signer.Domain))
			}
		}
		out = append(out, verified)
	}
	return out, nil
}

// discoverEndpoint reads _linkkeys_apis.<domain> TXT and returns the tcp=
// host[:port] linkkeys advertises for CSIL-RPC clients.
func (c *TCPClient) discoverEndpoint() (string, error) {
	txts, err := c.lookupTXT("_linkkeys_apis." + c.cfg.Domain)
	if err != nil {
		return "", err
	}
	for _, txt := range txts {
		fields := parseLinkkeysTXT(txt)
		if fields == nil {
			continue
		}
		if tcp := fields["tcp"]; tcp != "" {
			return tcp, nil
		}
	}
	return "", fmt.Errorf("no tcp= endpoint in _linkkeys_apis.%s TXT", c.cfg.Domain)
}

// discoverFingerprints reads _linkkeys.<domain> TXT and returns the published
// fp= domain signing key fingerprints (the trust anchor).
func (c *TCPClient) discoverFingerprints() ([]string, error) {
	txts, err := c.lookupTXT("_linkkeys." + c.cfg.Domain)
	if err != nil {
		return nil, err
	}
	for _, txt := range txts {
		if !strings.Contains(txt, "v=lk1") {
			continue
		}
		var fps []string
		for _, tok := range strings.Fields(txt) {
			if v, ok := strings.CutPrefix(tok, "fp="); ok && v != "" {
				fps = append(fps, strings.ToLower(v))
			}
		}
		if len(fps) > 0 {
			return fps, nil
		}
	}
	return nil, fmt.Errorf("no fp= fingerprints in _linkkeys.%s TXT", c.cfg.Domain)
}

// parseLinkkeysTXT parses a `v=lk1 k=v k=v` linkkeys TXT record into a map,
// returning nil for records that aren't lk1. Repeated keys keep the first.
func parseLinkkeysTXT(txt string) map[string]string {
	if !strings.Contains(txt, "v=lk1") {
		return nil
	}
	out := map[string]string{}
	for _, tok := range strings.Fields(txt) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		if _, exists := out[k]; !exists {
			out[k] = v
		}
	}
	return out
}

// ensurePort appends :defaultPort to a host that lacks one.
func ensurePort(addr, defaultPort string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(addr, defaultPort)
}

func normalizeFingerprints(in []string) []string {
	var out []string
	for _, fp := range in {
		fp = strings.ToLower(strings.TrimSpace(fp))
		if fp != "" {
			out = append(out, fp)
		}
	}
	return out
}
