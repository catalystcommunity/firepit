package csilservices

import (
	"context"
	"regexp"
	"slices"
	"strings"

	log "github.com/sirupsen/logrus"

	"github.com/catalystcommunity/firepit/api/internal/csil"
	"github.com/catalystcommunity/firepit/api/internal/linkkeys"
	"github.com/catalystcommunity/firepit/api/internal/store"
)

// deniedMessage is what a banned person sees. It does not show the rule or
// its reason.
const deniedMessage = "This forum does not accept sign-ins from this identity."

const (
	defaultUserPage = 50
	maxUserPage     = 200
	maxSigners      = 50
)

// accessService is the AccessService implementation. Each operation is for
// instance administrators only.
type accessService struct {
	store *store.Store
}

// NewAccessService constructs the AccessService implementation.
func NewAccessService(st *store.Store) csil.AccessService {
	return &accessService{store: st}
}

func (s *accessService) ListDenyRules(ctx context.Context, _ csil.Empty) (csil.DenyRuleList, error) {
	if _, aerr := requireAdmin(ctx); aerr != nil {
		return csil.DenyRuleList{}, aerr
	}
	rules, err := s.store.ListDenyRules(ctx)
	if err != nil {
		return csil.DenyRuleList{}, err
	}
	out := make([]csil.DenyRule, 0, len(rules))
	for _, rule := range rules {
		out = append(out, denyRuleToWire(rule))
	}
	return csil.DenyRuleList{Rules: out}, nil
}

// denyPattern is "<domain glob>" or "<user id glob>@<domain glob>".
var denyPattern = regexp.MustCompile(`^(?:[^\s@]+@)?[a-z0-9.*-]+$`)

func (s *accessService) AddDenyRule(ctx context.Context, req csil.AddDenyRuleRequest) (csil.DenyRule, error) {
	admin, aerr := requireAdmin(ctx)
	if aerr != nil {
		return csil.DenyRule{}, aerr
	}
	if err := req.Validate(); err != nil {
		return csil.DenyRule{}, Validation("pattern", err.Error())
	}
	pattern := strings.ToLower(strings.TrimSpace(req.Pattern))
	if !denyPattern.MatchString(pattern) {
		return csil.DenyRule{}, Validation("pattern", `use a domain ("example.com"), a domain pattern ("*.example.com"), or one identity ("user-id@example.com")`)
	}
	rule := store.DenyRule{Pattern: pattern, CreatedBy: admin.ID}
	if req.Reason != nil {
		rule.Reason = strings.TrimSpace(*req.Reason)
	}

	admins, err := s.store.ListAdmins(ctx)
	if err != nil {
		return csil.DenyRule{}, err
	}
	for _, u := range admins {
		if rule.Matches(u.LinkkeysDomain, u.LinkkeysUserID) {
			return csil.DenyRule{}, Validation("pattern", "this pattern matches the administrator @"+u.Handle)
		}
	}

	if err := s.store.CreateDenyRule(ctx, &rule); err != nil {
		if store.IsUniqueViolation(err) {
			return csil.DenyRule{}, Conflict("this pattern is already denied")
		}
		return csil.DenyRule{}, err
	}
	log.WithFields(log.Fields{"pattern": pattern, "admin": admin.ID}).Info("access: deny rule added")
	return denyRuleToWire(rule), nil
}

func (s *accessService) RemoveDenyRule(ctx context.Context, id csil.DenyRuleID) (csil.Empty, error) {
	admin, aerr := requireAdmin(ctx)
	if aerr != nil {
		return csil.Empty{}, aerr
	}
	if err := s.store.DeleteDenyRule(ctx, string(id)); err != nil {
		return csil.Empty{}, err
	}
	log.WithFields(log.Fields{"rule": string(id), "admin": admin.ID}).Info("access: deny rule removed")
	return csil.Empty{}, nil
}

func (s *accessService) ListClaimRules(ctx context.Context, _ csil.Empty) (csil.ClaimRuleList, error) {
	if _, aerr := requireAdmin(ctx); aerr != nil {
		return csil.ClaimRuleList{}, aerr
	}
	rules, err := s.store.ListClaimRules(ctx)
	if err != nil {
		return csil.ClaimRuleList{}, err
	}
	out := make([]csil.ClaimRule, 0, len(rules))
	for _, rule := range rules {
		out = append(out, claimRuleToWire(rule))
	}
	return csil.ClaimRuleList{Rules: out}, nil
}

var claimTypePattern = regexp.MustCompile(`^[A-Za-z0-9_.:/-]+$`)

func (s *accessService) SetClaimRule(ctx context.Context, req csil.SetClaimRuleRequest) (csil.ClaimRule, error) {
	admin, aerr := requireAdmin(ctx)
	if aerr != nil {
		return csil.ClaimRule{}, aerr
	}
	claimType := strings.TrimSpace(req.ClaimType)
	if len(claimType) > 128 || !claimTypePattern.MatchString(claimType) {
		return csil.ClaimRule{}, Validation("claim_type", `use a linkkeys claim type, for example "email"`)
	}
	signers := store.StringArray{}
	for _, signer := range req.TrustedSigners {
		domain, err := linkkeys.NormalizeDomain(signer)
		if err != nil {
			return csil.ClaimRule{}, Validation("trusted_signers", err.Error())
		}
		if !slices.Contains(signers, domain) {
			signers = append(signers, domain)
		}
	}
	if len(signers) > maxSigners {
		return csil.ClaimRule{}, Validation("trusted_signers", "too many domains")
	}
	if len(signers) == 0 && !req.TrustHomeDomain {
		return csil.ClaimRule{}, Validation("trusted_signers", "trust at least one domain to sign this claim")
	}
	rule := store.ClaimRule{
		ClaimType:       claimType,
		TrustHomeDomain: req.TrustHomeDomain,
		TrustedSigners:  signers,
		CreatedBy:       admin.ID,
	}
	if req.ExpectedValue != nil && *req.ExpectedValue != "" {
		if len(*req.ExpectedValue) > 500 {
			return csil.ClaimRule{}, Validation("expected_value", "the value is too long")
		}
		rule.ExpectedValue = req.ExpectedValue
	}
	if err := s.store.PutClaimRule(ctx, &rule); err != nil {
		return csil.ClaimRule{}, err
	}
	log.WithFields(log.Fields{"claim_type": claimType, "admin": admin.ID}).Info("access: claim rule set")
	return claimRuleToWire(rule), nil
}

func (s *accessService) RemoveClaimRule(ctx context.Context, id csil.ClaimRuleID) (csil.Empty, error) {
	admin, aerr := requireAdmin(ctx)
	if aerr != nil {
		return csil.Empty{}, aerr
	}
	if err := s.store.DeleteClaimRule(ctx, string(id)); err != nil {
		return csil.Empty{}, err
	}
	log.WithFields(log.Fields{"rule": string(id), "admin": admin.ID}).Info("access: claim rule removed")
	return csil.Empty{}, nil
}

func (s *accessService) ListUsers(ctx context.Context, req csil.ListUsersRequest) (csil.AccessUserPage, error) {
	if _, aerr := requireAdmin(ctx); aerr != nil {
		return csil.AccessUserPage{}, aerr
	}
	limit := defaultUserPage
	if req.Limit != nil && *req.Limit > 0 {
		limit = int(min(*req.Limit, maxUserPage))
	}
	var query, cursor string
	if req.Query != nil {
		query = strings.TrimPrefix(strings.TrimSpace(*req.Query), "@")
	}
	if req.Cursor != nil {
		cursor = string(*req.Cursor)
	}
	users, err := s.store.ListHumans(ctx, query, cursor, limit+1)
	if err != nil {
		return csil.AccessUserPage{}, err
	}
	rules, err := s.store.ListDenyRules(ctx)
	if err != nil {
		return csil.AccessUserPage{}, err
	}
	page := csil.AccessUserPage{Users: make([]csil.AccessUser, 0, len(users))}
	if len(users) > limit {
		users = users[:limit]
		next := csil.PageCursor(users[limit-1].ID)
		page.NextCursor = &next
	}
	for i := range users {
		page.Users = append(page.Users, csil.AccessUser{
			Profile:        profileToWire(&users[i]),
			LinkkeysUserId: users[i].LinkkeysUserID,
			Denied:         store.AnyDenies(rules, users[i].LinkkeysDomain, users[i].LinkkeysUserID),
		})
	}
	return page, nil
}

func (s *accessService) SetAdmin(ctx context.Context, req csil.SetAdminRequest) (csil.UserProfile, error) {
	admin, aerr := requireAdmin(ctx)
	if aerr != nil {
		return csil.UserProfile{}, aerr
	}
	if !req.Admin && string(req.UserId) == admin.ID {
		return csil.UserProfile{}, Validation("user_id", "you cannot remove your own administrator role")
	}
	user, err := s.store.GetUser(ctx, string(req.UserId))
	if err != nil || user.Kind != "human" {
		return csil.UserProfile{}, NotFound("user", "user not found")
	}
	if req.Admin {
		denied, err := s.store.IsDenied(ctx, user.LinkkeysDomain, user.LinkkeysUserID)
		if err != nil {
			return csil.UserProfile{}, err
		}
		if denied {
			return csil.UserProfile{}, Validation("user_id", "a deny rule matches this person; remove the rule first")
		}
	}
	if err := s.store.SetAdmin(ctx, user.ID, req.Admin); err != nil {
		return csil.UserProfile{}, err
	}
	log.WithFields(log.Fields{"user_id": user.ID, "is_admin": req.Admin, "admin": admin.ID}).Info("access: administrator role changed")
	if user, err = s.store.GetUser(ctx, user.ID); err != nil {
		return csil.UserProfile{}, err
	}
	return profileToWire(user), nil
}

// requestedClaims is what a login asks the IDP for. A claim with a rule is
// required. The names are optional: without them the account gets a name from
// the assertion.
func requestedClaims(rules []store.ClaimRule) linkkeys.ClaimRequest {
	var out linkkeys.ClaimRequest
	for _, rule := range rules {
		out.Required = append(out.Required, rule.ClaimType)
	}
	for _, name := range []string{"handle", "display_name"} {
		if !slices.Contains(out.Required, name) {
			out.Optional = append(out.Optional, name)
		}
	}
	return out
}

// checkClaimRules refuses the login unless each claim rule is met by a
// verified claim. It fails closed: when there are rules and the claims cannot
// be read or verified, the login fails. Administrators are exempt, so that a
// wrong rule cannot lock them out.
func checkClaimRules(ctx context.Context, st *store.Store, pki PKIClient, domain, userID string, info *linkkeys.UserInfo, infoErr error) error {
	rules, err := st.ListClaimRules(ctx)
	if err != nil || len(rules) == 0 {
		return err
	}
	user, err := st.FindUserByIdentity(ctx, domain, userID)
	if err != nil {
		return err
	}
	if IsInstanceAdmin(user) {
		return nil
	}
	if infoErr != nil {
		log.WithError(infoErr).Warn("auth callback: claim rules exist, but the claims could not be read")
		return Internal("could not read your claims")
	}
	verifier, ok := pki.(ClaimVerifier)
	if !ok {
		return Internal("the linkkeys transport cannot verify claims")
	}
	var relevant []linkkeys.Claim
	for _, claim := range info.Claims {
		if slices.ContainsFunc(rules, func(r store.ClaimRule) bool { return r.ClaimType == claim.ClaimType }) {
			relevant = append(relevant, claim)
		}
	}
	verified, err := verifier.VerifyClaims(domain, userID, relevant)
	if err != nil {
		log.WithError(err).Warn("auth callback: claim verification failed")
		return Internal("could not verify your claims")
	}
	for _, rule := range rules {
		if !claimRuleMet(rule, domain, verified) {
			log.WithFields(log.Fields{"claim_type": rule.ClaimType, "domain": domain}).Info("auth callback: a claim rule refused the login")
			return Forbidden(claimRuleMessage(rule))
		}
	}
	return nil
}

// claimRuleMet reports whether one of claims has the type and value of rule
// and a valid signature from a domain that rule trusts.
func claimRuleMet(rule store.ClaimRule, homeDomain string, claims []linkkeys.VerifiedClaim) bool {
	for _, claim := range claims {
		if claim.Type != rule.ClaimType || (rule.ExpectedValue != nil && claim.Value != *rule.ExpectedValue) {
			continue
		}
		for _, signer := range claim.Signers {
			if (rule.TrustHomeDomain && signer == homeDomain) || slices.Contains(rule.TrustedSigners, signer) {
				return true
			}
		}
	}
	return false
}

func claimRuleMessage(rule store.ClaimRule) string {
	signers := slices.Clone([]string(rule.TrustedSigners))
	if rule.TrustHomeDomain {
		signers = append([]string{"your own domain"}, signers...)
	}
	claim := `the claim "` + rule.ClaimType + `"`
	if rule.ExpectedValue != nil {
		claim += ` with the value "` + *rule.ExpectedValue + `"`
	}
	return "This forum requires " + claim + ", signed by " + strings.Join(signers, " or ") + "."
}

func denyRuleToWire(rule store.DenyRule) csil.DenyRule {
	out := csil.DenyRule{
		Id:        csil.DenyRuleID(rule.ID),
		Pattern:   rule.Pattern,
		CreatedBy: csil.UserID(rule.CreatedBy),
		CreatedAt: rule.CreatedAt,
	}
	if rule.Reason != "" {
		out.Reason = &rule.Reason
	}
	return out
}

func claimRuleToWire(rule store.ClaimRule) csil.ClaimRule {
	return csil.ClaimRule{
		Id:              csil.ClaimRuleID(rule.ID),
		ClaimType:       rule.ClaimType,
		ExpectedValue:   rule.ExpectedValue,
		TrustHomeDomain: rule.TrustHomeDomain,
		TrustedSigners:  append([]string{}, rule.TrustedSigners...),
		CreatedBy:       csil.UserID(rule.CreatedBy),
		CreatedAt:       rule.CreatedAt,
	}
}
