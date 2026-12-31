ALTER TABLE chat_session
    ADD COLUMN IF NOT EXISTS forked_from_session_id UUID,
    ADD COLUMN IF NOT EXISTS forked_from_message_id UUID,
    ADD COLUMN IF NOT EXISTS fork_context_pending BOOLEAN NOT NULL DEFAULT FALSE;
