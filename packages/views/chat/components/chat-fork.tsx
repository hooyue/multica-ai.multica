"use client";

import {
  createContext,
  use,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { toast } from "sonner";
import { ApiError, isMissingRouteError } from "@multica/core/api";
import { useForkChatSession } from "@multica/core/chat/mutations";
import { paths, useCurrentWorkspace } from "@multica/core/paths";
import type { ChatMessage } from "@multica/core/types";
import { GitBranch, Loader2 } from "@multica/ui/icons";
import { Button } from "@multica/ui/components/ui/button";
import { Tooltip, TooltipContent, TooltipTrigger } from "@multica/ui/components/ui/tooltip";
import { cn } from "@multica/ui/lib/utils";
import { useT } from "../../i18n";
import { useOptionalNavigation } from "../../navigation";

interface ChatForkValue {
  /** Fork the conversation up to `message` into a new session and open it in a new tab. */
  onFork: (message: ChatMessage) => void;
  /** Non-null while a fork request is in flight for the identified message. */
  forkingMessageId: string | null;
}

/** Null when forking is unavailable (no session, archived/revoked agent, or embedded surface). */
export const ChatForkContext = createContext<ChatForkValue | null>(null);

export function useChatFork({
  sessionId,
  canFork,
}: {
  sessionId: string | null;
  canFork: boolean;
}): ChatForkValue | null {
  const { t } = useT("chat");
  const workspace = useCurrentWorkspace();
  const wsId = workspace?.id ?? null;
  const slug = workspace?.slug ?? null;
  const navigation = useOptionalNavigation();
  const forkMutation = useForkChatSession();
  const [forkingMessageId, setForkingMessageId] = useState<string | null>(null);
  const inFlightRef = useRef(false);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const onFork = useCallback(
    (message: ChatMessage) => {
      if (!sessionId || !wsId || inFlightRef.current) return;
      inFlightRef.current = true;
      setForkingMessageId(message.id);

      const currentSlug = slug;
      const openInNewTab = navigation?.openInNewTab;
      const push = navigation?.push;

      void forkMutation
        .mutateAsync({
          workspaceId: wsId,
          sessionId,
          messageId: message.id,
        })
        .then(
          (forked) => {
            if (!forked.id) {
              toast.error(t(($) => $.fork.failed_toast));
              return;
            }
            const href = currentSlug ? paths.workspace(currentSlug).chatSession(forked.id) : null;
            if (href) {
              if (openInNewTab) {
                openInNewTab(href, forked.title, {
                  activate: true,
                  allowDuplicate: true,
                });
              } else if (typeof window !== "undefined") {
                const opened = window.open(href, "_blank", "noopener,noreferrer");
                if (!opened) {
                  push?.(href);
                }
              } else {
                push?.(href);
              }
            }
          },
          (err) => {
            if (isMissingRouteError(err)) {
              toast.error(t(($) => $.fork.unsupported_toast));
            } else if (err instanceof ApiError && err.status === 409) {
              toast.error(t(($) => $.fork.busy_toast));
            } else {
              toast.error(t(($) => $.fork.failed_toast));
            }
          },
        )
        .finally(() => {
          inFlightRef.current = false;
          if (mountedRef.current) {
            setForkingMessageId(null);
          }
        });
    },
    [forkMutation, navigation?.openInNewTab, navigation?.push, sessionId, slug, t, wsId],
  );

  return useMemo(
    () =>
      canFork && sessionId && wsId
        ? {
            onFork,
            forkingMessageId,
          }
        : null,
    [canFork, forkingMessageId, onFork, sessionId, wsId],
  );
}

/** Only settled assistant turns (not optimistic, notice, or command rows) can be forked from the footer. */
function isForkableAssistantMessage(message: ChatMessage): boolean {
  return (
    message.role === "assistant" &&
    !message.id.startsWith("optimistic:") &&
    message.message_kind !== "project_notice"
  );
}

export function ForkConversationButton({
  message,
  className,
}: {
  message: ChatMessage;
  className?: string;
}) {
  const { t } = useT("chat");
  const ctx = use(ChatForkContext);
  if (!ctx || !isForkableAssistantMessage(message)) return null;

  const isForkingThis = ctx.forkingMessageId === message.id;
  const isBusy = ctx.forkingMessageId !== null;
  const label = t(($) => $.fork.action);

  return (
    <Tooltip>
      <TooltipTrigger
        render={
          <Button
            type="button"
            variant="ghost"
            size="icon-xs"
            disabled={isBusy}
            className={cn("text-faint-foreground hover:text-foreground", className)}
            aria-label={label}
            onClick={() => ctx.onFork(message)}
          />
        }
      >
        {isForkingThis ? (
          <Loader2 className="size-3 animate-spin" />
        ) : (
          <GitBranch className="size-3" />
        )}
      </TooltipTrigger>
      <TooltipContent side="top">{label}</TooltipContent>
    </Tooltip>
  );
}
