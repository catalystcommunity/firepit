package store

import "testing"

func TestDenyRuleMatches(t *testing.T) {
	for _, tc := range []struct {
		pattern, domain, userID string
		want                    bool
	}{
		{"evil.example", "evil.example", "u1", true},
		{"evil.example", "EVIL.example", "", true},
		{"evil.example", "sub.evil.example", "u1", false},
		{"evil.example", "notevil.example", "u1", false},
		{"*.evil.example", "a.b.evil.example", "u1", true},
		{"*.evil.example", "evil.example", "u1", false},
		{"*spam*.example", "best-spam-here.example", "u1", true},
		{"*spam*.example", "ham.example", "u1", false},
		{"ab*ba", "aba", "u1", false}, // prefix and suffix must not overlap
		{"*", "anything.example", "u1", true},
		{"u1@evil.example", "evil.example", "U1", true},
		{"u1@evil.example", "evil.example", "u12", false},
		{"u1@evil.example", "evil.example", "", false}, // the person is not known yet
		{"u1@*.example", "evil.example", "u1", true},
		{"*@evil.example", "evil.example", "", false},
	} {
		if got := (DenyRule{Pattern: tc.pattern}).Matches(tc.domain, tc.userID); got != tc.want {
			t.Errorf("%q matches %s@%s = %v, want %v", tc.pattern, tc.userID, tc.domain, got, tc.want)
		}
	}
}
