-- Single statement: CREATE UNIQUE INDEX CONCURRENTLY cannot run inside a transaction.
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_user_push_tokens_platform_bundle_token
    ON user_push_tokens (platform, bundle_id, token);
