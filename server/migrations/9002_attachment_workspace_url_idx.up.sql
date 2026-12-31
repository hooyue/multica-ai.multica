CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_attachment_workspace_url
    ON attachment (workspace_id, url)
    WHERE chat_session_id IS NOT NULL OR chat_message_id IS NOT NULL;
