//go:build integration

package csilservices_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/catalystcommunity/firepit/api/internal/csil"
	"github.com/catalystcommunity/firepit/api/internal/csilservices"
	"github.com/catalystcommunity/firepit/api/internal/linkkeys"
	"github.com/catalystcommunity/firepit/api/internal/reqctx"
	"github.com/catalystcommunity/firepit/api/internal/store"
	"github.com/catalystcommunity/firepit/coredb"
)

// claimsPKI is an RP whose user presents claims with the given signers.
type claimsPKI struct {
	assertion linkkeys.Assertion
	infoErr   error
	claims    []linkkeys.VerifiedClaim
}

func (p *claimsPKI) SignRequest(string, string, linkkeys.ClaimRequest) (string, error) {
	return "signed", nil
}
func (p *claimsPKI) DecryptToken(string) (string, error) { return "assertion", nil }
func (p *claimsPKI) VerifyAssertion(string, string) (*linkkeys.Assertion, error) {
	a := p.assertion
	return &a, nil
}
func (p *claimsPKI) FetchUserInfo(_, domain, apiBase string) (*linkkeys.UserInfo, error) {
	if apiBase != "https://id."+domain {
		return nil, errors.New("api_base must be the IDP of the user, not of firepit: " + apiBase)
	}
	info := &linkkeys.UserInfo{UserID: p.assertion.UserID, Domain: domain}
	for _, c := range p.claims {
		info.Claims = append(info.Claims, linkkeys.Claim{ClaimType: c.Type, ClaimValue: []byte(c.Value)})
	}
	return info, p.infoErr
}
func (p *claimsPKI) VerifyClaims(string, string, []linkkeys.Claim) ([]linkkeys.VerifiedClaim, error) {
	return p.claims, nil
}

func TestAccessService(t *testing.T) {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:17",
		tcpostgres.WithDatabase("firepit_test"), tcpostgres.WithUsername("firepit"), tcpostgres.WithPassword("devpass123"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Terminate(ctx)) })
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	require.NoError(t, coredb.Up(dsn))
	gdb, err := store.Open(dsn)
	require.NoError(t, err)
	st := store.New(gdb)

	admin := &store.User{LinkkeysDomain: "home.example", LinkkeysUserID: "a1", Handle: "a1", Kind: "human", Roles: store.StringArray{"admin"}}
	member := &store.User{LinkkeysDomain: "friends.example", LinkkeysUserID: "m1", Handle: "member", DisplayName: "50%_off", Kind: "human"}
	bot := &store.User{LinkkeysDomain: "seed", LinkkeysUserID: "bot", Handle: "bot", Kind: "system"}
	for _, u := range []*store.User{admin, member, bot} {
		require.NoError(t, gdb.Create(u).Error)
	}
	svc := csilservices.NewAccessService(st)
	asAdmin := reqctx.WithUser(ctx, admin)

	opts := csilservices.LoginOptions{
		NonceSecret: []byte("secret"),
		LookupTXT: func(name string) ([]string, error) {
			if domain, ok := strings.CutPrefix(name, "_linkkeys_apis."); ok {
				return []string{"v=lk1 https=id." + domain}, nil
			}
			if _, ok := strings.CutPrefix(name, "_linkkeys."); ok {
				return []string{"v=lk1 fp=aa"}, nil
			}
			return nil, &net.DNSError{IsNotFound: true}
		},
	}
	login := func(domain, userID string, change func(*claimsPKI), claims ...linkkeys.VerifiedClaim) (*csilservices.CompleteLoginResult, error) {
		pki := &claimsPKI{claims: claims, assertion: linkkeys.Assertion{
			UserID: userID, Domain: domain, Nonce: linkkeys.MintNonce(opts.NonceSecret, domain), DisplayName: "From Assertion",
		}}
		if change != nil {
			change(pki)
		}
		return csilservices.CompleteLogin(ctx, st, pki, opts, domain, "token")
	}
	sessions := func(u *store.User) (n int64) {
		require.NoError(t, gdb.Model(&store.Session{}).Where("user_id = ?", u.ID).Count(&n).Error)
		return n
	}

	t.Run("every operation is for administrators only", func(t *testing.T) {
		for name, tc := range map[string]struct {
			ctx  context.Context
			code uint64
		}{
			"member":    {reqctx.WithUser(ctx, member), csilservices.CodeForbidden},
			"anonymous": {ctx, csilservices.CodeUnauthenticated},
		} {
			calls := map[string]error{}
			_, calls["list-deny-rules"] = svc.ListDenyRules(tc.ctx, csil.Empty{})
			_, calls["add-deny-rule"] = svc.AddDenyRule(tc.ctx, csil.AddDenyRuleRequest{Pattern: "x.example"})
			_, calls["remove-deny-rule"] = svc.RemoveDenyRule(tc.ctx, "x")
			_, calls["list-claim-rules"] = svc.ListClaimRules(tc.ctx, csil.Empty{})
			_, calls["set-claim-rule"] = svc.SetClaimRule(tc.ctx, csil.SetClaimRuleRequest{ClaimType: "email", TrustHomeDomain: true})
			_, calls["remove-claim-rule"] = svc.RemoveClaimRule(tc.ctx, "x")
			_, calls["list-users"] = svc.ListUsers(tc.ctx, csil.ListUsersRequest{})
			_, calls["set-admin"] = svc.SetAdmin(tc.ctx, csil.SetAdminRequest{UserId: csil.UserID(member.ID), Admin: true})
			for op, err := range calls {
				t.Run(name+" "+op, func(t *testing.T) { requireCode(t, err, tc.code) })
			}
		}
	})

	t.Run("deny rules", func(t *testing.T) {
		for _, bad := range []string{"", "two words", "a@b@c.example", "evil.example/x"} {
			_, err := svc.AddDenyRule(asAdmin, csil.AddDenyRuleRequest{Pattern: bad})
			requireCode(t, err, csilservices.CodeValidation)
		}
		for _, lockout := range []string{"*", "home.example", "*.example", "A1@home.example"} {
			_, err := svc.AddDenyRule(asAdmin, csil.AddDenyRuleRequest{Pattern: lockout})
			requireCode(t, err, csilservices.CodeValidation)
		}

		reason := "spam"
		rule, err := svc.AddDenyRule(asAdmin, csil.AddDenyRuleRequest{Pattern: " Friends.example ", Reason: &reason})
		require.NoError(t, err)
		require.Equal(t, "friends.example", rule.Pattern)
		_, err = svc.AddDenyRule(asAdmin, csil.AddDenyRuleRequest{Pattern: "friends.example"})
		requireCode(t, err, csilservices.CodeConflict)

		_, err = login("friends.example", "m1", nil)
		requireCode(t, err, csilservices.CodeForbidden)
		_, err = svc.SetAdmin(asAdmin, csil.SetAdminRequest{UserId: csil.UserID(member.ID), Admin: true})
		requireCode(t, err, csilservices.CodeValidation)

		page, err := svc.ListUsers(asAdmin, csil.ListUsersRequest{})
		require.NoError(t, err)
		require.Len(t, page.Users, 2, "system actors are not people")
		require.Equal(t, "member", page.Users[0].Profile.Handle)
		require.True(t, page.Users[0].Denied)
		require.False(t, page.Users[1].Denied)

		_, err = svc.RemoveDenyRule(asAdmin, rule.Id)
		require.NoError(t, err)
		_, err = svc.RemoveDenyRule(asAdmin, "not-a-uuid")
		require.NoError(t, err)
		list, err := svc.ListDenyRules(asAdmin, csil.Empty{})
		require.NoError(t, err)
		require.Empty(t, list.Rules)
		_, err = login("friends.example", "m1", nil)
		require.NoError(t, err)
	})

	t.Run("list-users pages and searches literally", func(t *testing.T) {
		limit, query := uint64(1), "%_"
		first, err := svc.ListUsers(asAdmin, csil.ListUsersRequest{Limit: &limit})
		require.NoError(t, err)
		require.NotNil(t, first.NextCursor)
		second, err := svc.ListUsers(asAdmin, csil.ListUsersRequest{Limit: &limit, Cursor: first.NextCursor})
		require.NoError(t, err)
		require.Nil(t, second.NextCursor)
		require.NotEqual(t, first.Users[0].Profile.Id, second.Users[0].Profile.Id)

		found, err := svc.ListUsers(asAdmin, csil.ListUsersRequest{Query: &query})
		require.NoError(t, err)
		require.Len(t, found.Users, 1)
		require.Equal(t, "m1", found.Users[0].LinkkeysUserId)
	})

	t.Run("claim rules", func(t *testing.T) {
		_, err := svc.SetClaimRule(asAdmin, csil.SetClaimRuleRequest{ClaimType: "email"})
		requireCode(t, err, csilservices.CodeValidation)
		_, err = svc.SetClaimRule(asAdmin, csil.SetClaimRuleRequest{ClaimType: "email", TrustedSigners: []string{"*.example"}})
		requireCode(t, err, csilservices.CodeValidation)

		_, _, err = st.CreateSession(ctx, admin.ID, 0)
		require.NoError(t, err)
		require.NotZero(t, sessions(member))
		yes := "true"
		rule, err := svc.SetClaimRule(asAdmin, csil.SetClaimRuleRequest{
			ClaimType: "age_over_21", ExpectedValue: &yes, TrustedSigners: []string{"Gov.example", "gov.example"},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"gov.example"}, rule.TrustedSigners)
		require.Zero(t, sessions(member), "a new rule must apply to people who are signed in")
		require.NotZero(t, sessions(admin))

		good := linkkeys.VerifiedClaim{Type: "age_over_21", Value: "true", Signers: []string{"gov.example"}}
		selfSigned := linkkeys.VerifiedClaim{Type: "age_over_21", Value: "true", Signers: []string{"friends.example"}}
		_, err = login("friends.example", "m1", nil, good)
		require.NoError(t, err)
		_, err = login("friends.example", "m1", nil, selfSigned)
		requireCode(t, err, csilservices.CodeForbidden)
		_, err = login("friends.example", "m1", nil)
		requireCode(t, err, csilservices.CodeForbidden)
		_, err = login("friends.example", "m1", func(p *claimsPKI) { p.infoErr = errors.New("IDP down") }, good)
		requireCode(t, err, csilservices.CodeInternal)

		// The replacement keeps one rule for the claim type.
		replaced, err := svc.SetClaimRule(asAdmin, csil.SetClaimRuleRequest{ClaimType: "age_over_21", TrustHomeDomain: true})
		require.NoError(t, err)
		require.Equal(t, rule.Id, replaced.Id)
		require.Nil(t, replaced.ExpectedValue)
		_, err = login("friends.example", "m1", nil, selfSigned)
		require.NoError(t, err)

		// Administrators are exempt, and the first login replaces the
		// placeholder names from firepit-seed.
		res, err := login("home.example", "a1", nil, linkkeys.VerifiedClaim{Type: "handle", Value: "Boss"})
		require.NoError(t, err)
		require.Equal(t, "boss", res.User.Handle)
		require.Equal(t, "From Assertion", res.User.DisplayName)
		require.Equal(t, admin.ID, res.User.ID)
		res, err = login("home.example", "a1", nil, linkkeys.VerifiedClaim{Type: "handle", Value: "Renamed"})
		require.NoError(t, err)
		require.Equal(t, "boss", res.User.Handle, "a real handle stays")

		_, err = svc.RemoveClaimRule(asAdmin, rule.Id)
		require.NoError(t, err)
		_, err = login("friends.example", "m1", nil)
		require.NoError(t, err)
	})

	t.Run("administrators", func(t *testing.T) {
		_, err := svc.SetAdmin(asAdmin, csil.SetAdminRequest{UserId: csil.UserID(admin.ID), Admin: false})
		requireCode(t, err, csilservices.CodeValidation)
		_, err = svc.SetAdmin(asAdmin, csil.SetAdminRequest{UserId: csil.UserID(bot.ID), Admin: true})
		requireCode(t, err, csilservices.CodeNotFound)
		for range 2 {
			profile, err := svc.SetAdmin(asAdmin, csil.SetAdminRequest{UserId: csil.UserID(member.ID), Admin: true})
			require.NoError(t, err)
			require.Equal(t, []string{"admin"}, profile.Roles)
		}
		profile, err := svc.SetAdmin(asAdmin, csil.SetAdminRequest{UserId: csil.UserID(member.ID), Admin: false})
		require.NoError(t, err)
		require.Empty(t, profile.Roles)
		require.Zero(t, sessions(member))
	})
}

func requireCode(t *testing.T, err error, code uint64) {
	t.Helper()
	var appErr *csilservices.AppError
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, code, appErr.Code, appErr.Message)
}
