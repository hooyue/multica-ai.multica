ALTER TABLE chat_session
    DROP COLUMN IF EXISTS fork_context_pending,
    DROP COLUMN IF EXISTS forked_from_message_id,
    DROP COLUMN IF EXISTS forked_from_session_id;
