// @vitest-environment node
import { describe, expect, it } from "vitest";
import { ChatSessionSchema, EMPTY_CHAT_SESSION } from "../api/schemas";
import { parseWithFallback } from "../api/schema";
import { sortChatSessions } from "./queries";
import type { ChatSession } from "../types";

describe("ChatSessionSchema fork compatibility", () => {
  it("parses forked_from metadata when provided by newer servers", () => {
    const parsed = parseWithFallback(
      {
        id: "sess-fork",
        workspace_id: "ws-1",
        agent_id: "agent-1",
        creator_id: "user-1",
        title: "Forked topic",
        status: "active",
        has_unread: false,
        forked_from_session_id: "sess-parent",
        forked_from_message_id: "msg-anchor",
        created_at: "2026-12-30T10:00:00Z",
        updated_at: "2026-12-30T10:00:00Z",
      },
      ChatSessionSchema,
      EMPTY_CHAT_SESSION,
      { endpoint: "POST /api/chat/sessions/:id/fork" },
    );
    expect(parsed.id).toBe("sess-fork");
    expect(parsed.forked_from_session_id).toBe("sess-parent");
    expect(parsed.forked_from_message_id).toBe("msg-anchor");
  });

  it("tolerates missing or malformed fork metadata for older/mixed servers", () => {
    const olderServer = parseWithFallback(
      {
        id: "sess-old",
        workspace_id: "ws-1",
        agent_id: "agent-1",
        creator_id: "user-1",
        title: "Legacy",
        status: "active",
        has_unread: false,
        created_at: "2026-12-30T10:00:00Z",
        updated_at: "2026-12-30T10:00:00Z",
      },
      ChatSessionSchema,
      EMPTY_CHAT_SESSION,
      { endpoint: "GET /api/chat/sessions" },
    );
    expect(olderServer.id).toBe("sess-old");
    expect(olderServer.forked_from_session_id).toBeUndefined();

    const malformed = parseWithFallback(
      {
        id: "sess-weird",
        workspace_id: "ws-1",
        agent_id: "agent-1",
        creator_id: "user-1",
        title: "Malformed fork field",
        status: "active",
        has_unread: false,
        forked_from_session_id: 12345,
        created_at: "2026-12-30T10:00:00Z",
        updated_at: "2026-12-30T10:00:00Z",
      },
      ChatSessionSchema,
      EMPTY_CHAT_SESSION,
      { endpoint: "GET /api/chat/sessions" },
    );
    expect(malformed.id).toBe("sess-weird");
    expect(malformed.forked_from_session_id).toBeUndefined();
  });
});

describe("sortChatSessions with forked sessions", () => {
  it("ranks a freshly forked session by created_at when copied last_message is older", () => {
    const olderActive: ChatSession = {
      id: "recent-chat",
      workspace_id: "ws-1",
      agent_id: "agent-1",
      creator_id: "user-1",
      title: "Yesterday chat",
      status: "active",
      has_unread: false,
      last_message: {
        content: "Yesterday reply",
        role: "assistant",
        created_at: "2026-12-29T10:00:00Z",
      },
      created_at: "2026-12-29T09:00:00Z",
      updated_at: "2026-12-29T10:00:00Z",
    };

    const freshlyForked: ChatSession = {
      id: "forked-chat",
      workspace_id: "ws-1",
      agent_id: "agent-1",
      creator_id: "user-1",
      title: "Forked from 3 days ago",
      status: "active",
      has_unread: false,
      forked_from_session_id: "parent-chat",
      forked_from_message_id: "msg-1",
      last_message: {
        content: "Copied reply from 3 days ago",
        role: "assistant",
        created_at: "2026-12-27T10:00:00Z",
      },
      created_at: "2026-12-30T10:00:00Z",
      updated_at: "2026-12-30T10:00:00Z",
    };

    const sorted = sortChatSessions([olderActive, freshlyForked]);
    expect(sorted.map((s) => s.id)).toEqual(["forked-chat", "recent-chat"]);
  });
});
