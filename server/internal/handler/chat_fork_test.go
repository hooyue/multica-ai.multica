package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestResolveForkChatTitle(t *testing.T) {
	if got := resolveForkChatTitle("  Custom branch  ", "Original"); got != "Custom branch" {
		t.Fatalf("resolveForkChatTitle(custom) = %q, want %q", got, "Custom branch")
	}
	if got := resolveForkChatTitle("   ", "Original title"); got != "Original title" {
		t.Fatalf("resolveForkChatTitle(fallback) = %q, want %q", got, "Original title")
	}
	longTitle := strings.Repeat("a", chatSessionTitleMaxLen+25)
	if got := resolveForkChatTitle("", longTitle); len([]rune(got)) != chatSessionTitleMaxLen {
		t.Fatalf("resolveForkChatTitle(long) rune len = %d, want %d", len([]rune(got)), chatSessionTitleMaxLen)
	}
}

func TestBuildForkAttachmentReplacer(t *testing.T) {
	oldID := uuid.NewString()
	newUUID := parseUUID(uuid.NewString())
	newID := uuidToString(newUUID)

	replacer := buildForkAttachmentReplacer(map[string]pgtype.UUID{oldID: newUUID})
	if replacer == nil {
		t.Fatal("expected non-nil replacer")
	}
	src := "Here is the avatar: ![avatar](" + util.AttachmentDownloadPath(oldID) + ") and text"
	got := replacer.Replace(src)
	want := "Here is the avatar: ![avatar](" + util.AttachmentDownloadPath(newID) + ") and text"
	if got != want {
		t.Fatalf("Replace = %q, want %q", got, want)
	}
}

func TestIsInFlightChatTaskStatus(t *testing.T) {
	for _, s := range []string{"queued", "dispatched", "running", "waiting_local_directory", "deferred"} {
		if !isInFlightChatTaskStatus(s) {
			t.Errorf("expected %q to be in-flight", s)
		}
	}
	for _, s := range []string{"completed", "failed", "cancelled", ""} {
		if isInFlightChatTaskStatus(s) {
			t.Errorf("expected %q not to be in-flight", s)
		}
	}
}

func TestForkChatSessionCopiesUpToAnchorAndProtectsSharedAttachments(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	ctx := t.Context()
	agentID, runtimeID, _ := createRuntimeGuardAgent(t, ctx)

	parentSessionID := dbfx.ChatSession(t, agentID, testutil.Cols{
		"title":      "Avatar brainstorming",
		"session_id": "parent-cli-session",
		"work_dir":   "/parent/workdir",
		"runtime_id": runtimeID,
	})

	addMsg := func(role, content string, minutesAgo int, extra testutil.Cols) string {
		cols := testutil.Cols{
			"chat_session_id": parentSessionID,
			"role":            role,
			"content":         content,
		}
		for k, v := range extra {
			cols[k] = v
		}
		id := dbfx.Insert(t, "chat_message", cols)
		dbfx.Exec(t, `UPDATE chat_message SET created_at = now() - make_interval(mins => $2) WHERE id = $1`, id, minutesAgo)
		return id
	}

	sharedURL := "https://cdn.example.test/attachments/fork-shared-" + uuid.NewString() + ".png"
	oldAttID := uuid.NewString()

	_ = addMsg("user", "Generate a robot avatar", 40, nil)
	reply1ID := addMsg("assistant", "Here it is: ![avatar]("+util.AttachmentDownloadPath(oldAttID)+")", 39, nil)
	dbfx.Exec(t, `
		INSERT INTO attachment (
			id, workspace_id, chat_session_id, chat_message_id,
			uploader_type, uploader_id, filename, url, content_type, size_bytes
		) VALUES ($1, $2, $3, $4, 'agent', $5, 'avatar.png', $6, 'image/png', 1024)
	`, oldAttID, testWorkspaceID, parentSessionID, reply1ID, agentID, sharedURL)

	_ = addMsg("user", "Can we tweak the antenna?", 38, testutil.Cols{"quoted_message_id": reply1ID})
	reply2ID := addMsg("assistant", "Done — single purple antenna.", 37, nil)
	_ = addMsg("user", "Actually make one for me too", 36, nil)
	_ = addMsg("assistant", "This message comes AFTER the fork point and must not be copied.", 35, nil)

	req := withURLParam(newRequest(http.MethodPost, "/api/chat/sessions/"+parentSessionID+"/fork", ForkChatSessionRequest{MessageID: reply2ID}), "sessionId", parentSessionID)
	w := testutil.Call(t, testHandler.ForkChatSession, req).Want(http.StatusCreated)

	var forkedResp ChatSessionResponse
	w.JSON(&forkedResp)
	if forkedResp.ID == "" || forkedResp.ID == parentSessionID {
		t.Fatalf("expected new forked session id, got %q", forkedResp.ID)
	}
	if forkedResp.Title != "Avatar brainstorming" {
		t.Fatalf("forked title = %q, want %q", forkedResp.Title, "Avatar brainstorming")
	}
	if forkedResp.ForkedFromSessionID == nil || *forkedResp.ForkedFromSessionID != parentSessionID {
		t.Fatalf("forked_from_session_id = %v, want %q", forkedResp.ForkedFromSessionID, parentSessionID)
	}
	if forkedResp.ForkedFromMessageID == nil || *forkedResp.ForkedFromMessageID != reply2ID {
		t.Fatalf("forked_from_message_id = %v, want %q", forkedResp.ForkedFromMessageID, reply2ID)
	}
	if forkedResp.IsProjectMain {
		t.Fatal("forked session must not inherit is_project_main")
	}

	forkedRow, err := testHandler.Queries.GetChatSession(ctx, parseUUID(forkedResp.ID))
	if err != nil {
		t.Fatalf("load forked session: %v", err)
	}
	if forkedRow.SessionID.Valid || forkedRow.WorkDir.Valid {
		t.Fatalf("forked session must start cold (session_id=%v, work_dir=%v)", forkedRow.SessionID, forkedRow.WorkDir)
	}
	if !forkedRow.ForkContextPending {
		t.Fatal("forked session must have fork_context_pending = true")
	}

	copiedMsgs, err := testHandler.Queries.ListChatMessages(ctx, parseUUID(forkedResp.ID))
	if err != nil {
		t.Fatalf("list forked messages: %v", err)
	}
	if len(copiedMsgs) != 4 {
		t.Fatalf("copied messages count = %d, want 4 (up to anchor only)", len(copiedMsgs))
	}
	for _, m := range copiedMsgs {
		if m.TaskID.Valid {
			t.Errorf("copied message %s unexpectedly kept task_id %s", uuidToString(m.ID), uuidToString(m.TaskID))
		}
		if strings.Contains(m.Content, "AFTER the fork point") {
			t.Errorf("post-anchor message leaked into forked session")
		}
	}

	// Verify quoted_message_id on copied user2 points to copied reply1 (not old reply1).
	copiedReply1 := copiedMsgs[1]
	copiedUser2 := copiedMsgs[2]
	if !copiedUser2.QuotedMessageID.Valid || copiedUser2.QuotedMessageID != copiedReply1.ID {
		t.Fatalf("copied quoted_message_id = %v, want %v", copiedUser2.QuotedMessageID, copiedReply1.ID)
	}

	// Verify attachment was cloned with a new ID and inline markdown reference was rewritten.
	clonedAtts, err := testHandler.Queries.ListAttachmentsByChatMessage(ctx, db.ListAttachmentsByChatMessageParams{
		ChatMessageID: copiedReply1.ID,
		WorkspaceID:   parseUUID(testWorkspaceID),
	})
	if err != nil || len(clonedAtts) != 1 {
		t.Fatalf("cloned attachments = %v (err=%v), want 1", clonedAtts, err)
	}
	newAttID := uuidToString(clonedAtts[0].ID)
	if newAttID == oldAttID {
		t.Fatal("cloned attachment must get a new ID")
	}
	if clonedAtts[0].Url != sharedURL {
		t.Fatalf("cloned attachment url = %q, want %q", clonedAtts[0].Url, sharedURL)
	}
	if !strings.Contains(copiedReply1.Content, util.AttachmentDownloadPath(newAttID)) {
		t.Fatalf("inline attachment path was not rewritten to new id: %q", copiedReply1.Content)
	}
	if strings.Contains(copiedReply1.Content, util.AttachmentDownloadPath(oldAttID)) {
		t.Fatalf("inline attachment path still references old id: %q", copiedReply1.Content)
	}

	// Verify deleting parent session does NOT mark the shared S3 URL for deletion
	// while the forked session still references it.
	parentRow, err := testHandler.Queries.GetChatSession(ctx, parseUUID(parentSessionID))
	if err != nil {
		t.Fatalf("load parent session: %v", err)
	}
	tx1, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx1: %v", err)
	}
	delParent, err := service.DeleteChatSessionRows(ctx, testHandler.Queries.WithTx(tx1), parentRow)
	if err != nil {
		tx1.Rollback(ctx)
		t.Fatalf("delete parent session: %v", err)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("commit tx1: %v", err)
	}
	for _, u := range delParent.AttachmentURLs {
		if u == sharedURL {
			t.Fatalf("parent delete unexpectedly returned shared attachment url %q for S3 deletion", sharedURL)
		}
	}

	// Deleting the forked session (last remaining reference) MUST now return the URL.
	tx2, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx2: %v", err)
	}
	delFork, err := service.DeleteChatSessionRows(ctx, testHandler.Queries.WithTx(tx2), forkedRow)
	if err != nil {
		tx2.Rollback(ctx)
		t.Fatalf("delete forked session: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("commit tx2: %v", err)
	}
	foundShared := false
	for _, u := range delFork.AttachmentURLs {
		if u == sharedURL {
			foundShared = true
			break
		}
	}
	if !foundShared {
		t.Fatalf("final delete of forked session did not return shared url %q in %v", sharedURL, delFork.AttachmentURLs)
	}
}

func TestForkChatSessionColdStartHandoffAndClearOnSessionBind(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	ctx := t.Context()
	agentID, runtimeID, _ := createRuntimeGuardAgent(t, ctx)

	parentSessionID := dbfx.ChatSession(t, agentID, testutil.Cols{
		"title":      "Architecture chat",
		"session_id": "parent-warm-session",
		"runtime_id": runtimeID,
	})
	m1 := dbfx.Insert(t, "chat_message", testutil.Cols{
		"chat_session_id": parentSessionID,
		"role":            "user",
		"content":         "We chose Postgres over SQLite for concurrency.",
	})
	dbfx.Exec(t, `UPDATE chat_message SET created_at = now() - interval '10 minutes' WHERE id = $1`, m1)
	m2 := dbfx.Insert(t, "chat_message", testutil.Cols{
		"chat_session_id": parentSessionID,
		"role":            "assistant",
		"content":         "Understood, Postgres with pgxpool.",
	})
	dbfx.Exec(t, `UPDATE chat_message SET created_at = now() - interval '9 minutes' WHERE id = $1`, m2)

	req := withURLParam(newRequest(http.MethodPost, "/api/chat/sessions/"+parentSessionID+"/fork", ForkChatSessionRequest{MessageID: m2}), "sessionId", parentSessionID)
	w := testutil.Call(t, testHandler.ForkChatSession, req).Want(http.StatusCreated)
	var forkedResp ChatSessionResponse
	w.JSON(&forkedResp)

	// Turn 1 in forked session: claim must inject forked conversation context and have empty PriorSessionID.
	task1ID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id":      runtimeID,
		"chat_session_id": forkedResp.ID,
		"status":          "dispatched",
	})
	dbfx.Exec(t, `UPDATE agent_task_queue SET chat_input_task_id = id WHERE id = $1`, task1ID)
	dbfx.Insert(t, "chat_message", testutil.Cols{
		"chat_session_id": forkedResp.ID,
		"role":            "user",
		"content":         "Now let's design the migration strategy.",
		"task_id":         task1ID,
	})

	claim1 := claimChatTask(t, task1ID)
	if claim1.PriorSessionID != "" {
		t.Fatalf("turn 1 PriorSessionID = %q, want empty cold start", claim1.PriorSessionID)
	}
	if !strings.Contains(claim1.ChatMessage, "[Forked Conversation Context") {
		t.Fatalf("turn 1 ChatMessage missing fork handoff header: %q", claim1.ChatMessage)
	}
	if !strings.Contains(claim1.ChatMessage, "Postgres over SQLite") ||
		!strings.Contains(claim1.ChatMessage, "Postgres with pgxpool") ||
		!strings.Contains(claim1.ChatMessage, "Now let's design the migration strategy.") {
		t.Fatalf("turn 1 ChatMessage missing prior or current content: %q", claim1.ChatMessage)
	}

	// Completing turn 1 binds a new provider session and clears fork_context_pending.
	if err := testHandler.Queries.UpdateChatSessionSession(ctx, db.UpdateChatSessionSessionParams{
		ID:        parseUUID(forkedResp.ID),
		AgentID:   parseUUID(agentID),
		SessionID: pgtype.Text{String: "forked-cli-session-1", Valid: true},
		RuntimeID: parseUUID(runtimeID),
	}); err != nil {
		t.Fatalf("UpdateChatSessionSession: %v", err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, task1ID)

	// Turn 2 resumes the new provider session directly without re-injecting the fork prefix.
	task2ID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id":      runtimeID,
		"chat_session_id": forkedResp.ID,
		"status":          "dispatched",
	})
	dbfx.Exec(t, `UPDATE agent_task_queue SET chat_input_task_id = id WHERE id = $1`, task2ID)
	dbfx.Insert(t, "chat_message", testutil.Cols{
		"chat_session_id": forkedResp.ID,
		"role":            "user",
		"content":         "Add rollback instructions too.",
		"task_id":         task2ID,
	})

	claim2 := claimChatTask(t, task2ID)
	if claim2.PriorSessionID != "forked-cli-session-1" {
		t.Fatalf("turn 2 PriorSessionID = %q, want %q", claim2.PriorSessionID, "forked-cli-session-1")
	}
	if strings.Contains(claim2.ChatMessage, "[Forked Conversation Context") {
		t.Fatalf("turn 2 unexpectedly re-injected fork handoff: %q", claim2.ChatMessage)
	}
}

func TestForkChatSessionRejectsInFlightAnchor(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	ctx := t.Context()
	agentID, runtimeID, _ := createRuntimeGuardAgent(t, ctx)
	parentSessionID := dbfx.ChatSession(t, agentID, testutil.Cols{
		"title":      "Busy chat",
		"runtime_id": runtimeID,
	})
	runningTaskID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id":      runtimeID,
		"chat_session_id": parentSessionID,
		"status":          "running",
	})
	anchorID := dbfx.Insert(t, "chat_message", testutil.Cols{
		"chat_session_id": parentSessionID,
		"role":            "assistant",
		"content":         "Still streaming...",
		"task_id":         runningTaskID,
	})

	req := withURLParam(newRequest(http.MethodPost, "/api/chat/sessions/"+parentSessionID+"/fork", ForkChatSessionRequest{MessageID: anchorID}), "sessionId", parentSessionID)
	testutil.Call(t, testHandler.ForkChatSession, req).Want(http.StatusConflict)
}
