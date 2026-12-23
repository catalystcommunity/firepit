package linkkeys

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	regularrp "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go"
	rpapi "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go/generated"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/fxamacker/cbor/v2"

	"github.com/catalystcommunity/firepit/api/internal/transport"
)

func TestParseLinkkeysTXT(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		txt  string
		want map[string]string
	}{
		{"apis", "v=lk1 tcp=idp.example:4987 https=idp.example/api", map[string]string{"v": "lk1", "tcp": "idp.example:4987", "https": "idp.example/api"}},
		{"no-port", "v=lk1 tcp=idp.example", map[string]string{"v": "lk1", "tcp": "idp.example"}},
		{"repeated-key-keeps-first", "v=lk1 tcp=a tcp=b", map[string]string{"v": "lk1", "tcp": "a"}},
		{"not-lk1", "v=spf1 include:_spf.google.com", nil},
		{"junk", "totally unrelated text", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseLinkkeysTXT(tc.txt); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseLinkkeysTXT(%q) = %v, want %v", tc.txt, got, tc.want)
			}
		})
	}
}

func TestEnsurePort(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"idp.example":      "idp.example:4987",
		"idp.example:9000": "idp.example:9000",
		"127.0.0.1":        "127.0.0.1:4987",
	}
	for in, want := range cases {
		if got := ensurePort(in, DefaultTCPPort); got != want {
			t.Errorf("ensurePort(%q) = %q, want %q", in, got, want)
		}
	}
}

const testDomain = "rp.example"

func TestTCPClient_SignRequest_RoundTrip(t *testing.T) {
	t.Parallel()
	srv := startFakeRP(t, func(req *transport.RpcRequest) transport.HandlerOutcome {
		if req.Service != "Rp" || req.Op != "sign-request" {
			return transport.Transport(transport.StatusUnknownServiceOrOp, "bad route")
		}
		if req.Auth == nil || *req.Auth != "secret-key" {
			return transport.Transport(transport.StatusUnauthenticated, "bad auth")
		}
		var in map[string]any
		if err := cbor.Unmarshal(req.Payload, &in); err != nil {
			return transport.Transport(transport.StatusInternal, err.Error())
		}
		// The RP gets the application from the API key.
		if _, ok := in["application_id"]; ok {
			return transport.Transport(transport.StatusInternal, "sign-request contained the obsolete application_id")
		}
		b, _ := cbor.Marshal(map[string]string{"signed_request": "signed:" + in["callback_url"].(string) + ":" + in["nonce"].(string)})
		return transport.Reply("RpSignResponse", b)
	})
	got, err := srv.client(t).SignRequest("https://app/callback", "nonce-123", ClaimRequest{})
	if err != nil {
		t.Fatalf("SignRequest: %v", err)
	}
	if want := "signed:https://app/callback:nonce-123"; got != want {
		t.Fatalf("SignRequest = %q, want %q", got, want)
	}
}

func TestTCPClient_SignRequest_RejectsErrorAndUnknownVariant(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"RpError", "RpDecryptResponse"} {
		t.Run(variant, func(t *testing.T) {
			srv := startFakeRP(t, func(*transport.RpcRequest) transport.HandlerOutcome {
				payload, _ := cbor.Marshal(map[string]any{"code": 2, "message": "application mismatch"})
				return transport.Reply(variant, payload)
			})
			_, err := srv.client(t).SignRequest("https://app/callback", "n", ClaimRequest{})
			if err == nil {
				t.Fatalf("accepted %s", variant)
			}
			if variant == "RpError" && !strings.Contains(err.Error(), "RP error 2: application mismatch") {
				t.Fatal(err)
			}
		})
	}
}

func TestTCPClient_VerifyAssertion(t *testing.T) {
	t.Parallel()
	for _, verified := range []bool{true, false} {
		srv := startFakeRP(t, func(req *transport.RpcRequest) transport.HandlerOutcome {
			in, err := rpapi.DecodeRpVerifyRequest(req.Payload)
			if err != nil {
				return transport.Transport(transport.StatusInternal, err.Error())
			}
			name := "Ada"
			b, err := rpapi.EncodeRpVerifyResponse(rpapi.RpVerifyResponse{
				Verified: verified,
				Assertion: rpapi.IdentityAssertion{
					UserId: "u1", Domain: in.ExpectedDomain, Audience: testDomain, Nonce: "n1",
					IssuedAt:         time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
					ExpiresAt:        time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC),
					AuthorizedClaims: []string{"email"},
					DisplayName:      &name,
				},
			})
			if err != nil {
				return transport.Transport(transport.StatusInternal, err.Error())
			}
			return transport.Reply("RpVerifyResponse", b)
		})
		a, err := srv.client(t).VerifyAssertion("signed-blob", "idp.example")
		if !verified {
			if err == nil {
				t.Fatal("expected error when verified=false, got nil")
			}
			continue
		}
		if err != nil {
			t.Fatalf("VerifyAssertion: %v", err)
		}
		want := &Assertion{
			UserID: "u1", Domain: "idp.example", Audience: testDomain, Nonce: "n1",
			IssuedAt: "2026-01-01T00:00:00Z", ExpiresAt: "2026-01-01T00:10:00Z",
			DisplayName: "Ada", AuthorizedClaims: []string{"email"},
		}
		if !reflect.DeepEqual(a, want) {
			t.Fatalf("assertion = %+v, want %+v", a, want)
		}
	}
}

func TestTCPClient_FetchUserInfo_RoundTrip(t *testing.T) {
	t.Parallel()
	srv := startFakeRP(t, func(req *transport.RpcRequest) transport.HandlerOutcome {
		in, err := rpapi.DecodeRpUserInfoRequest(req.Payload)
		if err != nil || in.Token != "tok" || in.ApiBase != "https://idp.example" || in.Domain != testDomain {
			return transport.Transport(transport.StatusInternal, "unexpected request fields")
		}
		b, err := rpapi.EncodeUserInfo(rpapi.UserInfo{
			UserId: "u1", Domain: testDomain, DisplayName: "Ada Lovelace",
			Claims: []rpapi.Claim{{ClaimId: "c1", UserId: "u1", ClaimType: "email", ClaimValue: []byte("ada@example.com")}},
		})
		if err != nil {
			return transport.Transport(transport.StatusInternal, err.Error())
		}
		return transport.Reply("UserInfo", b)
	})
	info, err := srv.client(t).FetchUserInfo("tok", testDomain, "https://idp.example")
	if err != nil {
		t.Fatalf("FetchUserInfo: %v", err)
	}
	if info.DisplayName != "Ada Lovelace" || info.ClaimValues()["email"] != "ada@example.com" {
		t.Fatalf("user info decoded wrong: %+v", info)
	}
}

func TestTCPClient_SignRequest_AsksForClaims(t *testing.T) {
	t.Parallel()
	srv := startFakeRP(t, func(req *transport.RpcRequest) transport.HandlerOutcome {
		in, err := rpapi.DecodeRpSignRequest(req.Payload)
		if err != nil || !reflect.DeepEqual(in.RequestedClaims, &rpapi.ClaimRequest{
			Required: []rpapi.RequestedClaim{
				{ClaimType: "email", Datatype: rpapi.ClaimValueTypeEmail},
				{ClaimType: "age_over_21", Datatype: rpapi.ClaimValueTypeBool},
			},
			Optional: []rpapi.RequestedClaim{{ClaimType: "handle", Datatype: rpapi.ClaimValueTypeText}},
		}) {
			return transport.Transport(transport.StatusInternal, "unexpected requested claims")
		}
		b, _ := rpapi.EncodeRpSignResponse(rpapi.RpSignResponse{SignedRequest: "x"})
		return transport.Reply("RpSignResponse", b)
	})
	if _, err := srv.client(t).SignRequest("https://app/callback", "n",
		ClaimRequest{Required: []string{"email", "age_over_21"}, Optional: []string{"handle"}}); err != nil {
		t.Fatal(err)
	}
}

// Only a current claim counts, and only the domains with a valid signature
// are its signers.
func TestTCPClient_VerifyClaims(t *testing.T) {
	t.Parallel()
	srv := startFakeRP(t, func(req *transport.RpcRequest) transport.HandlerOutcome {
		in, err := rpapi.DecodeRpVerifyClaimsRequest(req.Payload)
		if err != nil || req.Op != "verify-claims" || in.SubjectDomain != "idp.example" || in.UserId != "u1" || len(in.Claims) != 2 {
			return transport.Transport(transport.StatusInternal, "unexpected request")
		}
		b, err := rpapi.EncodeRpVerifyClaimsResponse(rpapi.RpVerifyClaimsResponse{Checks: []rpapi.ClaimCheck{
			{ClaimId: "c1", ClaimType: "email", ClaimStatus: rpapi.ClaimCheckStatusValid, SigningDomains: []rpapi.DomainSignatureCheck{
				{Domain: "IDP.example", Status: rpapi.ClaimCheckStatusValid},
				{Domain: "gov.example", Status: rpapi.ClaimCheckStatusExpired},
			}},
			{ClaimId: "c2", ClaimType: "age_over_21", ClaimStatus: rpapi.ClaimCheckStatusExpired, SigningDomains: []rpapi.DomainSignatureCheck{
				{Domain: "gov.example", Status: rpapi.ClaimCheckStatusValid},
			}},
		}})
		if err != nil {
			return transport.Transport(transport.StatusInternal, err.Error())
		}
		return transport.Reply("RpVerifyClaimsResponse", b)
	})
	claim := func(id, claimType, value string) Claim {
		return Claim{signed: rpapi.Claim{ClaimId: id, UserId: "u1", ClaimType: claimType, ClaimValue: []byte(value)}}
	}
	got, err := srv.client(t).VerifyClaims("idp.example", "u1", []Claim{claim("c1", "email", "a@b.example"), claim("c2", "age_over_21", "true")})
	if err != nil {
		t.Fatal(err)
	}
	if want := []VerifiedClaim{{Type: "email", Value: "a@b.example", Signers: []string{"idp.example"}}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("VerifyClaims = %+v, want %+v", got, want)
	}
}

// A server that cannot prove a pinned domain key must never see the API key.
func TestTCPClient_RefusesUnprovenServer(t *testing.T) {
	t.Parallel()
	otherPub, _, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*fakeRP, *TCPConfig){
		"unpinned key": func(_ *fakeRP, cfg *TCPConfig) {
			cfg.Fingerprints = []string{regularrp.Fingerprint(otherPub.Bytes())}
		},
		"other domain": func(_ *fakeRP, cfg *TCPConfig) { cfg.Domain = "other.example" },
		"relayed proof": func(srv *fakeRP, _ *TCPConfig) {
			srv.exporter = bytes.Repeat([]byte{1}, regularrp.ChannelBindingExporterLen)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			srv := startFakeRP(t, func(*transport.RpcRequest) transport.HandlerOutcome {
				b, _ := cbor.Marshal(map[string]string{"signed_request": "x"})
				return transport.Reply("RpSignResponse", b)
			})
			cfg := srv.config()
			change(srv, &cfg)
			c, err := NewTCPClient(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.SignRequest("cb", "n", ClaimRequest{})
			var refused *regularrp.ChannelBindingError
			if !errors.As(err, &refused) {
				t.Fatalf("err = %v, want a ChannelBindingError", err)
			}
			if n := srv.requests.Load(); n != 0 {
				t.Fatalf("sent %d requests to an unproven server", n)
			}
		})
	}
}

// A long-lived client must follow a key rotation in DNS without a restart.
func TestTCPClient_DiscoversFromDNSOnEachCall(t *testing.T) {
	t.Parallel()
	srv := startFakeRP(t, func(*transport.RpcRequest) transport.HandlerOutcome {
		b, _ := cbor.Marshal(map[string]string{"signed_request": "x"})
		return transport.Reply("RpSignResponse", b)
	})
	c, err := NewTCPClient(TCPConfig{Domain: testDomain, APIKey: "secret-key"})
	if err != nil {
		t.Fatal(err)
	}
	published := "00"
	c.lookupTXT = func(name string) ([]string, error) {
		switch name {
		case "_linkkeys_apis." + testDomain:
			return []string{"v=lk1 tcp=" + srv.addr}, nil
		case "_linkkeys." + testDomain:
			return []string{"unrelated", "v=lk1 fp=" + published}, nil
		}
		return nil, errors.New("unexpected lookup " + name)
	}
	if _, err := c.SignRequest("cb", "n", ClaimRequest{}); err == nil {
		t.Fatal("accepted a key that DNS does not publish")
	}
	published = "00 fp=" + srv.fingerprint()
	if _, err := c.SignRequest("cb", "n", ClaimRequest{}); err != nil {
		t.Fatalf("after the DNS change: %v", err)
	}
}

func TestNewTCPClient_RequiresDomainForDiscovery(t *testing.T) {
	t.Parallel()
	for _, cfg := range []TCPConfig{{}, {Addr: "rp.example"}, {Fingerprints: []string{"00"}}} {
		if _, err := NewTCPClient(cfg); err == nil {
			t.Errorf("NewTCPClient(%+v) succeeded", cfg)
		}
	}
}

// --- fake RP ---

// fakeRP is a TLS CSIL-RPC server with a throwaway certificate and an
// ML-DSA-65 domain key, like a real linkkeys TCP endpoint.
type fakeRP struct {
	addr     string
	pub      *mldsa65.PublicKey
	priv     *mldsa65.PrivateKey
	exporter []byte // when set, signed instead of the session's own exporter
	requests atomic.Int64
}

func (s *fakeRP) fingerprint() string { return regularrp.Fingerprint(s.pub.Bytes()) }

func (s *fakeRP) config() TCPConfig {
	return TCPConfig{Domain: testDomain, APIKey: "secret-key", Addr: s.addr, Fingerprints: []string{s.fingerprint()}}
}

func (s *fakeRP) client(t *testing.T) *TCPClient {
	t.Helper()
	c, err := NewTCPClient(s.config())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func startFakeRP(t *testing.T, handler func(*transport.RpcRequest) transport.HandlerOutcome) *fakeRP {
	t.Helper()
	pub, priv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &certKey.PublicKey, certKey)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: certKey}},
		MinVersion:   tls.VersionTLS13,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	s := &fakeRP{addr: ln.Addr().String(), pub: pub, priv: priv}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn.(*tls.Conn), handler)
		}
	}()
	return s
}

func (s *fakeRP) serve(conn *tls.Conn, handler func(*transport.RpcRequest) transport.HandlerOutcome) {
	defer conn.Close()
	if err := conn.Handshake(); err != nil {
		return
	}
	bound := false
	srv := transport.NewRpcServer(transport.NewStreamCarrier(net.Conn(conn)))
	for {
		served, err := srv.ServeOne(func(req *transport.RpcRequest) transport.HandlerOutcome {
			if !bound {
				bound = true
				return s.bind(conn, req)
			}
			s.requests.Add(1)
			return handler(req)
		})
		if err != nil || !served {
			return
		}
	}
}

func (s *fakeRP) bind(conn *tls.Conn, req *transport.RpcRequest) transport.HandlerOutcome {
	if req.Service != "Handshake" || req.Op != "bind" || req.Auth != nil {
		return transport.Transport(transport.StatusInternal, "the first frame must be an unauthenticated Handshake/bind")
	}
	exporter := s.exporter
	if exporter == nil {
		state := conn.ConnectionState()
		var err error
		if exporter, err = state.ExportKeyingMaterial(regularrp.ChannelBindingExporterLabel, nil, regularrp.ChannelBindingExporterLen); err != nil {
			return transport.Transport(transport.StatusInternal, err.Error())
		}
	}
	sig := make([]byte, mldsa65.SignatureSize)
	role := rpapi.ChannelBindingRoleServer
	if err := mldsa65.SignTo(s.priv, regularrp.BindingPayload(testDomain, role, exporter), nil, true, sig); err != nil {
		return transport.Transport(transport.StatusInternal, err.Error())
	}
	b, err := rpapi.EncodeChannelBindResponse(rpapi.ChannelBindResponse{ServerProof: rpapi.ChannelBindingProof{
		Domain: testDomain, Role: role, Algorithm: regularrp.AlgorithmMlDsa65, PublicKey: s.pub.Bytes(), Signature: sig,
	}})
	if err != nil {
		return transport.Transport(transport.StatusInternal, err.Error())
	}
	return transport.Reply("ChannelBindResponse", b)
}
