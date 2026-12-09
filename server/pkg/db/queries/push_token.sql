-- name: UpsertUserPushToken :one
-- Re-assigns user_id when the same physical device switches accounts so the
-- previous user stops receiving notifications on this device.
INSERT INTO user_push_tokens (user_id, platform, token, bundle_id, environment, last_used_at)
VALUES ($1, $2, $3, $4, $5, now())
ON CONFLICT (platform, bundle_id, token)
DO UPDATE SET
    user_id = EXCLUDED.user_id,
    environment = EXCLUDED.environment,
    updated_at = now(),
    last_used_at = now()
RETURNING *;

-- name: DeleteUserPushTokenByUserAndToken :execrows
DELETE FROM user_push_tokens
WHERE user_id = $1
  AND token = $2
  AND (sqlc.arg('bundle_id')::text = '' OR bundle_id = sqlc.arg('bundle_id'));

-- name: ListUserPushTokensByUserID :many
SELECT * FROM user_push_tokens
WHERE user_id = $1
ORDER BY updated_at DESC, id DESC;

-- name: DeleteUserPushTokenByToken :execrows
DELETE FROM user_push_tokens
WHERE token = $1;

-- name: TouchUserPushTokenLastUsed :exec
UPDATE user_push_tokens
SET last_used_at = now()
WHERE id = $1;
