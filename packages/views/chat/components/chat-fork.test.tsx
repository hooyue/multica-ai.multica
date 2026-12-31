import { describe, expect, it, vi, beforeEach } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { I18nProvider } from "@multica/core/i18n/react";
import { TooltipProvider } from "@multica/ui/components/ui/tooltip";
import type { ChatMessage, ChatSession } from "@multica/core/types";
import type { ReactNode } from "react";
import enChat from "../../locales/en/chat.json";

const { forkMutateAsync, mockOpenInNewTab, mockPush, toastError } = vi.hoisted(() => ({
  forkMutateAsync: vi.fn(),
  mockOpenInNewTab: vi.fn(),
  mockPush: vi.fn(),
  toastError: vi.fn(),
}));

let mockNav: { openInNewTab?: typeof mockOpenInNewTab; push: typeof mockPush } | null = {
  openInNewTab: mockOpenInNewTab,
  push: mockPush,
};

vi.mock("sonner", () => ({
  toast: {
    error: toastError,
    success: vi.fn(),
  },
}));

vi.mock("@multica/core/chat/mutations", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@multica/core/chat/mutations")>();
  return {
    ...actual,
    useForkChatSession: () => ({
      mutateAsync: forkMutateAsync,
      isPending: false,
    }),
  };
});

vi.mock("@multica/core/paths", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@multica/core/paths")>();
  return {
    ...actual,
    useCurrentWorkspace: () => ({ id: "ws-1", slug: "acme" }),
    useWorkspaceSlug: () => "acme",
  };
});

vi.mock("../../navigation", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../navigation")>();
  return {
    ...actual,
    useOptionalNavigation: () => mockNav,
  };
});

import { ApiError } from "@multica/core/api";
import { ChatForkContext, ForkConversationButton, useChatFork } from "./chat-fork";

function Wrapper({ children }: { children: ReactNode }) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return (
    <QueryClientProvider client={qc}>
      <I18nProvider locale="en" resources={{ en: { chat: enChat } }}>
        <TooltipProvider>{children}</TooltipProvider>
      </I18nProvider>
    </QueryClientProvider>
  );
}

function makeMessage(overrides: Partial<ChatMessage> = {}): ChatMessage {
  return {
    id: "msg-assistant-1",
    chat_session_id: "sess-1",
    role: "assistant",
    content: "Here is a pixel avatar.",
    task_id: null,
    created_at: "2026-12-30T03:10:00Z",
    ...overrides,
  };
}

function ForkHarness({
  sessionId,
  canFork,
  message,
}: {
  sessionId: string | null;
  canFork: boolean;
  message: ChatMessage;
}) {
  const fork = useChatFork({ sessionId, canFork });
  return (
    <ChatForkContext value={fork}>
      <ForkConversationButton message={message} />
    </ChatForkContext>
  );
}

describe("ForkConversationButton & useChatFork", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockNav = {
      openInNewTab: mockOpenInNewTab,
      push: mockPush,
    };
  });

  it("renders only for settled assistant messages and hides for user/optimistic/notice rows", () => {
    const onFork = vi.fn();
    const { rerender } = render(
      <Wrapper>
        <ChatForkContext value={{ onFork, forkingMessageId: null }}>
          <ForkConversationButton message={makeMessage()} />
        </ChatForkContext>
      </Wrapper>,
    );

    const btn = screen.getByRole("button", { name: enChat.fork.action });
    fireEvent.click(btn);
    expect(onFork).toHaveBeenCalledTimes(1);

    for (const hiddenMsg of [
      makeMessage({ role: "user" }),
      makeMessage({ id: "optimistic:123" }),
      makeMessage({ message_kind: "project_notice" }),
    ]) {
      rerender(
        <Wrapper>
          <ChatForkContext value={{ onFork, forkingMessageId: null }}>
            <ForkConversationButton message={hiddenMsg} />
          </ChatForkContext>
        </Wrapper>,
      );
      expect(screen.queryByRole("button", { name: enChat.fork.action })).toBeNull();
    }
  });

  it("opens the forked session in a new desktop tab with allowDuplicate=true", async () => {
    const forkedSession: ChatSession = {
      id: "sess-fork-2",
      workspace_id: "ws-1",
      agent_id: "agent-1",
      creator_id: "user-1",
      title: "Avatar brainstorming",
      status: "active",
      has_unread: false,
      forked_from_session_id: "sess-1",
      forked_from_message_id: "msg-assistant-1",
      created_at: "2026-12-30T10:00:00Z",
      updated_at: "2026-12-30T10:00:00Z",
    };
    forkMutateAsync.mockResolvedValueOnce(forkedSession);

    render(
      <Wrapper>
        <ForkHarness sessionId="sess-1" canFork message={makeMessage()} />
      </Wrapper>,
    );

    fireEvent.click(screen.getByRole("button", { name: enChat.fork.action }));

    await waitFor(() => {
      expect(forkMutateAsync).toHaveBeenCalledWith({
        workspaceId: "ws-1",
        sessionId: "sess-1",
        messageId: "msg-assistant-1",
      });
      expect(mockOpenInNewTab).toHaveBeenCalledWith(
        "/acme/chat?session=sess-fork-2",
        "Avatar brainstorming",
        { activate: true, allowDuplicate: true },
      );
    });
  });

  it("opens a new browser tab on web and falls back to push when popup-blocked", async () => {
    mockNav = { push: mockPush };
    const openSpy = vi.spyOn(window, "open").mockReturnValueOnce(null);
    forkMutateAsync.mockResolvedValueOnce({
      id: "sess-fork-web",
      workspace_id: "ws-1",
      agent_id: "agent-1",
      creator_id: "user-1",
      title: "Web fork",
      status: "active",
      has_unread: false,
      created_at: "2026-12-30T10:00:00Z",
      updated_at: "2026-12-30T10:00:00Z",
    } satisfies ChatSession);

    render(
      <Wrapper>
        <ForkHarness sessionId="sess-1" canFork message={makeMessage()} />
      </Wrapper>,
    );

    fireEvent.click(screen.getByRole("button", { name: enChat.fork.action }));

    await waitFor(() => {
      expect(openSpy).toHaveBeenCalledWith(
        "/acme/chat?session=sess-fork-web",
        "_blank",
        "noopener,noreferrer",
      );
      expect(mockPush).toHaveBeenCalledWith("/acme/chat?session=sess-fork-web");
    });
    openSpy.mockRestore();
  });

  it("toasts a friendly message when talking to an older server without the fork route", async () => {
    forkMutateAsync.mockRejectedValueOnce(new ApiError("404 page not found", 404, "Not Found"));

    render(
      <Wrapper>
        <ForkHarness sessionId="sess-1" canFork message={makeMessage()} />
      </Wrapper>,
    );

    fireEvent.click(screen.getByRole("button", { name: enChat.fork.action }));

    await waitFor(() => {
      expect(toastError).toHaveBeenCalledWith(enChat.fork.unsupported_toast);
    });
  });
});
