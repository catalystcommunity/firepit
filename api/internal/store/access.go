package store

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RoleAdmin is the users.roles entry for an instance administrator.
const RoleAdmin = "admin"

// IsAdmin reports whether u is an instance administrator.
func (u *User) IsAdmin() bool {
	for _, role := range u.Roles {
		if role == RoleAdmin {
			return true
		}
	}
	return false
}

// DenyRule mirrors the `identity_deny_rules` table. Pattern is lowercase:
// "<domain glob>" or "<linkkeys user id glob>@<domain glob>".
type DenyRule struct {
	ID        string    `gorm:"column:id;type:uuid;primaryKey;default:generate_ulid()"`
	Pattern   string    `gorm:"column:pattern;not null"`
	Reason    string    `gorm:"column:reason;not null"`
	CreatedBy string    `gorm:"column:created_by;type:uuid;not null"`
	CreatedAt time.Time `gorm:"column:created_at;not null"`
}

func (DenyRule) TableName() string { return "identity_deny_rules" }

// Matches reports whether the rule denies the identity userID@domain. An
// empty userID means that only the domain is known: then only a rule for a
// whole domain can match.
func (r DenyRule) Matches(domain, userID string) bool {
	domain, userID = strings.ToLower(domain), strings.ToLower(userID)
	userGlob, domainGlob, hasUser := strings.Cut(r.Pattern, "@")
	if !hasUser {
		return globMatch(r.Pattern, domain)
	}
	return userID != "" && globMatch(userGlob, userID) && globMatch(domainGlob, domain)
}

// globMatch matches s against pattern, in which "*" is any run of characters.
func globMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	first, last := parts[0], parts[len(parts)-1]
	if len(s) < len(first)+len(last) || !strings.HasPrefix(s, first) || !strings.HasSuffix(s, last) {
		return false
	}
	s = s[len(first) : len(s)-len(last)]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(s, part)
		if i < 0 {
			return false
		}
		s = s[i+len(part):]
	}
	return true
}

// ClaimRule mirrors the `identity_claim_rules` table.
type ClaimRule struct {
	ID              string      `gorm:"column:id;type:uuid;primaryKey;default:generate_ulid()"`
	ClaimType       string      `gorm:"column:claim_type;not null"`
	ExpectedValue   *string     `gorm:"column:expected_value"`
	TrustHomeDomain bool        `gorm:"column:trust_home_domain;not null"`
	TrustedSigners  StringArray `gorm:"column:trusted_signers;type:text[];not null"`
	CreatedBy       string      `gorm:"column:created_by;type:uuid;not null"`
	CreatedAt       time.Time   `gorm:"column:created_at;not null"`
}

func (ClaimRule) TableName() string { return "identity_claim_rules" }

// ListDenyRules returns every deny rule, newest first.
func (s *Store) ListDenyRules(ctx context.Context) ([]DenyRule, error) {
	var rules []DenyRule
	err := s.DB.WithContext(ctx).Order("id DESC").Find(&rules).Error
	return rules, err
}

// IsDenied reports whether a deny rule matches the identity (see
// DenyRule.Matches).
func (s *Store) IsDenied(ctx context.Context, domain, userID string) (bool, error) {
	rules, err := s.ListDenyRules(ctx)
	if err != nil {
		return false, err
	}
	return AnyDenies(rules, domain, userID), nil
}

// AnyDenies reports whether one of rules matches the identity.
func AnyDenies(rules []DenyRule, domain, userID string) bool {
	for _, rule := range rules {
		if rule.Matches(domain, userID) {
			return true
		}
	}
	return false
}

// CreateDenyRule inserts rule. It returns a unique violation (see
// IsUniqueViolation) when the pattern already exists.
func (s *Store) CreateDenyRule(ctx context.Context, rule *DenyRule) error {
	return s.DB.WithContext(ctx).Create(rule).Error
}

// DeleteDenyRule removes a rule. An unknown or malformed id is a no-op.
func (s *Store) DeleteDenyRule(ctx context.Context, id string) error {
	return s.DB.WithContext(ctx).Delete(&DenyRule{}, "id::text = ?", id).Error
}

// ListClaimRules returns every claim rule, by claim type.
func (s *Store) ListClaimRules(ctx context.Context) ([]ClaimRule, error) {
	var rules []ClaimRule
	err := s.DB.WithContext(ctx).Order("claim_type").Find(&rules).Error
	return rules, err
}

// PutClaimRule creates or replaces the rule for rule.ClaimType. In the same
// transaction it ends the session of each person who is not an
// administrator, because those sign-ins were not checked against this rule.
func (s *Store) PutClaimRule(ctx context.Context, rule *ClaimRule) error {
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "claim_type"}},
			DoUpdates: clause.AssignmentColumns([]string{"expected_value", "trust_home_domain", "trusted_signers", "created_by", "created_at"}),
		}).Create(rule).Error; err != nil {
			return err
		}
		// On a conflict the row keeps its id, so read the stored row.
		if err := tx.Where("claim_type = ?", rule.ClaimType).Take(rule).Error; err != nil {
			return err
		}
		return tx.Exec(`DELETE FROM sessions USING users
			WHERE users.id = sessions.user_id AND NOT (? = ANY(users.roles))`, RoleAdmin).Error
	})
}

// DeleteClaimRule removes a rule. An unknown or malformed id is a no-op.
func (s *Store) DeleteClaimRule(ctx context.Context, id string) error {
	return s.DB.WithContext(ctx).Delete(&ClaimRule{}, "id::text = ?", id).Error
}

// DeleteAllClaimRules removes every claim rule and returns the count. It is
// the operator recovery path for a rule that nobody can meet.
func (s *Store) DeleteAllClaimRules(ctx context.Context) (int64, error) {
	res := s.DB.WithContext(ctx).Where("true").Delete(&ClaimRule{})
	return res.RowsAffected, res.Error
}

// ListAdmins returns every instance administrator.
func (s *Store) ListAdmins(ctx context.Context) ([]User, error) {
	var users []User
	err := s.DB.WithContext(ctx).Where("? = ANY(roles)", RoleAdmin).Find(&users).Error
	return users, err
}

// SetAdmin grants or removes the administrator role. Removal also ends the
// sessions of the user, because administrators are exempt from claim rules.
func (s *Store) SetAdmin(ctx context.Context, userID string, admin bool) error {
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		roles := gorm.Expr("array_remove(roles, ?)", RoleAdmin)
		if admin {
			roles = gorm.Expr("array_append(array_remove(roles, ?), ?)", RoleAdmin, RoleAdmin)
		}
		if err := tx.Model(&User{}).Where("id = ?", userID).Update("roles", roles).Error; err != nil {
			return err
		}
		if admin {
			return nil
		}
		return tx.Where("user_id = ?", userID).Delete(&Session{}).Error
	})
}

// ListHumans returns people (not system actors), newest first. query matches
// part of the handle, display name, domain, or linkkeys user id. beforeID
// continues after the last row of the previous page.
func (s *Store) ListHumans(ctx context.Context, query, beforeID string, limit int) ([]User, error) {
	q := s.DB.WithContext(ctx).Where("kind = 'human'")
	if query != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(query) + "%"
		q = q.Where("(handle ILIKE @q OR display_name ILIKE @q OR linkkeys_domain ILIKE @q OR linkkeys_user_id ILIKE @q)", map[string]any{"q": like})
	}
	if beforeID != "" {
		q = q.Where("id::text < ?", beforeID)
	}
	var users []User
	err := q.Order("id::text DESC").Limit(limit).Find(&users).Error
	return users, err
}
