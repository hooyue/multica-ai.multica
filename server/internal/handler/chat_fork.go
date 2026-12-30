package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const (
	// forkChatMaxMessages caps how many historical messages a single fork copies
	// into a new session so a pathological session cannot exhaust memory/tx time.
	forkChatMaxMessages = 5000

	// Cold-start handoff budgets for a forked personal chat's first turn.
	forkHandoffMessageLimit = 20
	forkHandoffMsgMaxRunes  = 1500
	forkHandoffMaxChars     = 18000
)

type ForkChatSessionRequest struct {
	MessageID string `json:"message_id"`
	Title     string `json:"title"`
}

// ForkChatSession handles POST /api/chat/sessions/{sessionId}/fork.
// It creates a new personal chat session containing a snapshot copy of visible
// messages (and cloned attachment rows) up to and including req.MessageID.
// The new session starts with session_id = NULL and fork_context_pending = TRUE
// so the first claimed turn injects prior context without touching or polluting
// the parent session's underlying provider session or worktree.
func (h *Handler) ForkChatSession(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	workspaceID := ctxWorkspaceID(r.Context())
	sourceSessionID := chi.URLParam(r, "sessionId")

	source, ok := h.loadChatSessionForUser(w, r, userID, workspaceID, sourceSessionID)
	if !ok {
		return
	}

	var req ForkChatSessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.MessageID) == "" {
		writeError(w, http.StatusBadRequest, "message_id is required")
		return
	}
	anchorID, ok := parseUUIDOrBadRequest(w, strings.TrimSpace(req.MessageID), "message_id")
	if !ok {
		return
	}

	// Verify the target agent is still active and invocable by the caller.
	agent, err := h.Queries.GetAgentInWorkspace(r.Context(), db.GetAgentInWorkspaceParams{
		ID:          source.AgentID,
		WorkspaceID: source.WorkspaceID,
	})
	if err != nil {
		writeError(w, http.StatusNotFound, "agent not found")
		return
	}
	if agent.ArchivedAt.Valid {
		writeError(w, http.StatusBadRequest, "agent is archived")
		return
	}
	actorType, actorID := h.resolveActor(r, userID, workspaceID)
	if !h.canInvokeAgent(r.Context(), agent, actorType, actorID, h.invokeOriginatorFromRequest(r, actorType, actorID), workspaceID) {
		writeError(w, http.StatusForbidden, "you do not have access to this agent")
		return
	}

	// Preserve project context only when both caller and agent owner can still
	// see the project; otherwise drop it cleanly rather than blocking the fork.
	projectID := pgtype.UUID{Valid: false}
	if source.ProjectID.Valid {
		principals := []pgtype.UUID{parseUUID(userID)}
		if agent.OwnerID.Valid {
			principals = append(principals, agent.OwnerID)
		}
		hidden, accessErr := projectaccess.ForPrincipals(r.Context(), h.Queries, source.WorkspaceID, principals...)
		if accessErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to resolve project access")
			return
		}
		if hidden.CanSeeProject(source.ProjectID) {
			projectID = source.ProjectID
		}
	}

	title := resolveForkChatTitle(req.Title, source.Title)

	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start transaction")
		return
	}
	defer tx.Rollback(r.Context())
	qtx := h.Queries.WithTx(tx)

	if _, err := qtx.LockWorkspaceForChatSessionCreate(r.Context(), source.WorkspaceID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "workspace not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to lock workspace")
		return
	}
	if projectID.Valid {
		if _, err := qtx.LockProjectForChatSessionCreate(r.Context(), db.LockProjectForChatSessionCreateParams{
			ID:          projectID,
			WorkspaceID: source.WorkspaceID,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				projectID = pgtype.UUID{Valid: false}
			} else {
				writeError(w, http.StatusInternalServerError, "failed to lock project")
				return
			}
		}
	}
	if _, err := qtx.LockChatSessionForAppend(r.Context(), source.ID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "chat session not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to lock chat session")
		return
	}

	anchor, err := qtx.GetChatMessageForFork(r.Context(), db.GetChatMessageForForkParams{
		ID:            anchorID,
		ChatSessionID: source.ID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "message not found in this chat session")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load fork anchor message")
		return
	}
	if anchor.TaskID.Valid {
		task, taskErr := qtx.GetAgentTask(r.Context(), anchor.TaskID)
		if taskErr != nil && !errors.Is(taskErr, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "failed to check message task status")
			return
		}
		if taskErr == nil && isInFlightChatTaskStatus(task.Status) {
			writeError(w, http.StatusConflict, "wait for the current reply to finish before forking")
			return
		}
	}

	srcMessages, err := qtx.ListChatMessagesUpToAnchor(r.Context(), db.ListChatMessagesUpToAnchorParams{
		ChatSessionID:   source.ID,
		AnchorCreatedAt: anchor.CreatedAt,
		AnchorID:        anchor.ID,
		RowLimit:        forkChatMaxMessages + 1,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load chat history for fork")
		return
	}
	if len(srcMessages) > forkChatMaxMessages {
		srcMessages = srcMessages[len(srcMessages)-forkChatMaxMessages:]
	}

	srcMsgIDs := make([]pgtype.UUID, len(srcMessages))
	for i, m := range srcMessages {
		srcMsgIDs[i] = m.ID
	}
	attsByOldMsg := make(map[string][]db.Attachment)
	if len(srcMsgIDs) > 0 {
		srcAtts, attErr := qtx.ListAttachmentsByChatMessageIDs(r.Context(), db.ListAttachmentsByChatMessageIDsParams{
			Column1:     srcMsgIDs,
			WorkspaceID: source.WorkspaceID,
		})
		if attErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to load chat attachments for fork")
			return
		}
		for _, a := range srcAtts {
			if a.ChatMessageID.Valid {
				key := uuidToString(a.ChatMessageID)
				attsByOldMsg[key] = append(attsByOldMsg[key], a)
			}
		}
	}

	forked, err := qtx.CreateForkedChatSession(r.Context(), db.CreateForkedChatSessionParams{
		ID:                  dbid.NewV7(),
		WorkspaceID:         source.WorkspaceID,
		AgentID:             source.AgentID,
		CreatorID:           parseUUID(userID),
		Title:               title,
		ProjectID:           projectID,
		ForkedFromSessionID: source.ID,
		ForkedFromMessageID: anchor.ID,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create forked chat session")
		return
	}

	// Pre-allocate new UUIDs for every copied message and attachment so quoted
	// message links and inline `/api/attachments/<id>` URLs can be rewritten in
	// one pass.
	msgIDMap := make(map[string]pgtype.UUID, len(srcMessages))
	attIDMap := make(map[string]pgtype.UUID)
	for _, m := range srcMessages {
		oldKey := uuidToString(m.ID)
		msgIDMap[oldKey] = dbid.NewV7()
		for _, a := range attsByOldMsg[oldKey] {
			attIDMap[uuidToString(a.ID)] = dbid.NewV7()
		}
	}
	attReplacer := buildForkAttachmentReplacer(attIDMap)

	var lastCopied *db.ChatMessage
	for _, m := range srcMessages {
		oldKey := uuidToString(m.ID)
		newMsgID := msgIDMap[oldKey]

		quotedID := pgtype.UUID{Valid: false}
		if m.QuotedMessageID.Valid {
			if mapped, ok := msgIDMap[uuidToString(m.QuotedMessageID)]; ok {
				quotedID = mapped
			}
		}

		content := m.Content
		if attReplacer != nil && content != "" {
			content = attReplacer.Replace(content)
		}

		copied, insertErr := qtx.CreateForkedChatMessage(r.Context(), db.CreateForkedChatMessageParams{
			ID:              newMsgID,
			ChatSessionID:   forked.ID,
			Role:            m.Role,
			Content:         content,
			CreatedAt:       m.CreatedAt,
			FailureReason:   m.FailureReason,
			ElapsedMs:       m.ElapsedMs,
			MessageKind:     normalizeMessageKind(m.MessageKind),
			QuotedMessageID: quotedID,
		})
		if insertErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to copy chat messages for fork")
			return
		}
		copiedCopy := copied
		lastCopied = &copiedCopy

		for _, a := range attsByOldMsg[oldKey] {
			newAttID := attIDMap[uuidToString(a.ID)]
			if _, cloneErr := qtx.CreateClonedChatAttachment(r.Context(), db.CreateClonedChatAttachmentParams{
				ID:            newAttID,
				WorkspaceID:   a.WorkspaceID,
				ChatSessionID: forked.ID,
				ChatMessageID: newMsgID,
				UploaderType:  a.UploaderType,
				UploaderID:    a.UploaderID,
				Filename:      a.Filename,
				Url:           a.Url,
				ContentType:   a.ContentType,
				SizeBytes:     a.SizeBytes,
				Width:         a.Width,
				Height:        a.Height,
				CreatedAt:     a.CreatedAt,
			}); cloneErr != nil {
				writeError(w, http.StatusInternalServerError, "failed to clone chat attachments for fork")
				return
			}
		}
	}

	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit forked chat session")
		return
	}

	resolvedSessionID := uuidToString(forked.ID)
	h.publishChat(protocol.EventChatSessionCreated, workspaceID, "member", userID, resolvedSessionID, protocol.ChatSessionCreatedPayload{
		WorkspaceID:   workspaceID,
		ChatSessionID: resolvedSessionID,
		AgentID:       uuidToString(forked.AgentID),
		CreatorID:     uuidToString(forked.CreatorID),
		Title:         forked.Title,
	})

	resp := chatSessionToResponse(forked)
	if lastCopied != nil {
		resp.LastMessage = buildChatLastMessage(lastCopied.CreatedAt, lastCopied.Content, lastCopied.Role, lastCopied.FailureReason, lastCopied.MessageKind)
	}
	writeJSON(w, http.StatusCreated, resp)
}

func isInFlightChatTaskStatus(status string) bool {
	switch status {
	case "queued", "dispatched", "running", "waiting_local_directory", "deferred":
		return true
	default:
		return false
	}
}

func resolveForkChatTitle(requested, sourceTitle string) string {
	t := strings.TrimSpace(requested)
	if t == "" {
		t = strings.TrimSpace(sourceTitle)
	}
	if utf8.RuneCountInString(t) > chatSessionTitleMaxLen {
		t = string([]rune(t)[:chatSessionTitleMaxLen])
	}
	return t
}

func buildForkAttachmentReplacer(attIDMap map[string]pgtype.UUID) *strings.Replacer {
	if len(attIDMap) == 0 {
		return nil
	}
	pairs := make([]string, 0, len(attIDMap)*2)
	for oldID, newUUID := range attIDMap {
		newID := uuidToString(newUUID)
		if oldID == "" || newID == "" || oldID == newID {
			continue
		}
		pairs = append(pairs, util.AttachmentDownloadPath(oldID), util.AttachmentDownloadPath(newID))
	}
	if len(pairs) == 0 {
		return nil
	}
	return strings.NewReplacer(pairs...)
}

// buildForkChatHandoffPrefix builds a bounded chronological recap of prior
// turns copied into a forked personal chat for its first cold-start claim.
// Runs inside the daemon claim path with zero LLM calls, mirroring
// buildProjectLeadHandoffPrefix.
func (h *Handler) buildForkChatHandoffPrefix(
	ctx context.Context,
	cs db.ChatSession,
	excludeIDs []pgtype.UUID,
) string {
	fetchLimit := int32(forkHandoffMessageLimit + len(excludeIDs) + 8)
	rows, err := h.Queries.ListForkHandoffMessages(ctx, db.ListForkHandoffMessagesParams{
		ChatSessionID: cs.ID,
		RowLimit:      fetchLimit,
	})
	if err != nil || len(rows) == 0 {
		return ""
	}

	excluded := make(map[string]struct{}, len(excludeIDs))
	for _, id := range excludeIDs {
		if id.Valid {
			excluded[uuidToString(id)] = struct{}{}
		}
	}

	candidateIDs := make([]pgtype.UUID, 0, len(rows))
	for _, row := range rows {
		if _, skip := excluded[uuidToString(row.ID)]; skip {
			continue
		}
		candidateIDs = append(candidateIDs, row.ID)
	}
	if len(candidateIDs) == 0 {
		return ""
	}

	attsByMsg := make(map[pgtype.UUID][]db.Attachment)
	if atts, attErr := h.Queries.ListAttachmentsByChatMessageIDs(ctx, db.ListAttachmentsByChatMessageIDsParams{
		Column1:     candidateIDs,
		WorkspaceID: cs.WorkspaceID,
	}); attErr == nil {
		for _, a := range atts {
			if a.ChatMessageID.Valid {
				attsByMsg[a.ChatMessageID] = append(attsByMsg[a.ChatMessageID], a)
			}
		}
	}

	realRows := make([]db.ListForkHandoffMessagesRow, 0, len(rows))
	for _, row := range rows {
		if _, skip := excluded[uuidToString(row.ID)]; skip {
			continue
		}
		if strings.TrimSpace(row.Content) == "" && len(attsByMsg[row.ID]) == 0 {
			continue
		}
		realRows = append(realRows, row)
	}
	if len(realRows) == 0 {
		return ""
	}

	selectedLines := make([]string, 0, min(len(realRows), forkHandoffMessageLimit))
	totalRunes := 0
	for _, row := range realRows {
		if len(selectedLines) >= forkHandoffMessageLimit {
			break
		}
		label := "User"
		if row.Role == "assistant" {
			label = "Assistant"
		}
		snippet := truncateRunesWithEllipsis(strings.TrimSpace(row.Content), forkHandoffMsgMaxRunes)
		attMeta := service.FormatChatMessageAttachmentMetadata(attsByMsg[row.ID])
		body := snippet
		if attMeta != "" {
			if body != "" {
				body += " " + attMeta
			} else {
				body = attMeta
			}
		}
		line := fmt.Sprintf("- %s: %s\n", label, body)
		lineRunes := utf8.RuneCountInString(line)
		if len(selectedLines) > 0 && totalRunes+lineRunes > forkHandoffMaxChars {
			break
		}
		selectedLines = append(selectedLines, line)
		totalRunes += lineRunes
	}
	if len(selectedLines) == 0 {
		return ""
	}

	// Reverse newest-first selection back into chronological order.
	for i, j := 0, len(selectedLines)-1; i < j; i, j = i+1, j-1 {
		selectedLines[i], selectedLines[j] = selectedLines[j], selectedLines[i]
	}

	truncatedOlder := len(selectedLines) < len(realRows) || len(rows) >= int(fetchLimit)

	var b strings.Builder
	b.WriteString("[Forked Conversation Context — prior turns copied from the parent chat up to the fork point]\n")
	for _, line := range selectedLines {
		b.WriteString(line)
	}
	if truncatedOlder {
		b.WriteString("[Note: Earlier turns before the excerpt above were omitted to stay compact. Full prior messages remain stored in this chat session — inspect them with `multica chat history` or `multica chat search \"<keywords>\"` if needed.]\n")
	} else {
		b.WriteString("[Note: This conversation was forked from an earlier chat at the last turn above. Continue naturally from this point.]\n")
	}
	b.WriteString("[End Forked Conversation Context]")
	return b.String()
}
