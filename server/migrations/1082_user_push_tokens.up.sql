-- User iOS push notification device tokens for direct APNs delivery.
--
-- No foreign keys (repo rule): user ownership is resolved and transferred on
-- UPSERT when a different account logs in on the same device, and invalid/logged-out
-- tokens are deleted explicitly in application code.
CREATE TABLE IF NOT EXISTS user_push_tokens (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      UUID NOT NULL,
    platform     TEXT NOT NULL CHECK (platform IN ('ios')),
    token        TEXT NOT NULL,
    bundle_id    TEXT NOT NULL,
    environment  TEXT NOT NULL CHECK (environment IN ('production', 'sandbox')),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ
);
