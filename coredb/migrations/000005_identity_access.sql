-- +goose Up
-- Who can sign in. Every linkkeys identity can, unless a deny rule matches
-- it or it does not meet a claim rule. The API checks deny rules on each
-- request and claim rules at sign-in.
CREATE TABLE identity_deny_rules (
    id          uuid PRIMARY KEY DEFAULT generate_ulid(),
    pattern     text NOT NULL UNIQUE,
    reason      text NOT NULL DEFAULT '',
    created_by  uuid NOT NULL REFERENCES users,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE identity_claim_rules (
    id                 uuid PRIMARY KEY DEFAULT generate_ulid(),
    claim_type         text NOT NULL UNIQUE,
    expected_value     text,
    trust_home_domain  boolean NOT NULL,
    trusted_signers    text[] NOT NULL DEFAULT ARRAY[]::text[],
    created_by         uuid NOT NULL REFERENCES users,
    created_at         timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT identity_claim_rules_signer_check
        CHECK (trust_home_domain OR cardinality(trusted_signers) > 0)
);

-- +goose Down
DROP TABLE identity_claim_rules;
DROP TABLE identity_deny_rules;
