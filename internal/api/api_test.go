package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"chattoneko/internal/auth"
	"chattoneko/internal/config"
	"chattoneko/internal/db"
	"chattoneko/internal/engine"
	"chattoneko/internal/mcphub"
	"chattoneko/internal/media"
	"chattoneko/internal/provider"
	"chattoneko/internal/store"
)

// testPassword is the plaintext password used by auth-enabled test servers
// (auth is env-var driven in production; tests inject it via TestStore).
const testPassword = "pw"

// ---- fakes ----

// quickProvider streams a short answer and finishes.
type quickProvider struct{}

func (quickProvider) StreamChat(_ context.Context, _ []provider.Message, _ []provider.Tool, _ provider.GenParams) (*provider.EventStream, error) {
	es := provider.NewEventStream(16, nil)
	go func() {
		es.Publish(provider.StreamEvent{Kind: provider.EventTextDelta, Text: "answer"})
		es.Publish(provider.StreamEvent{Kind: provider.EventDone, Finish: "stop"})
		es.Finish(nil)
	}()
	return es, nil
}

// blockingProvider streams a prefix then waits for cancellation.
type blockingProvider struct{}

func (blockingProvider) StreamChat(ctx context.Context, _ []provider.Message, _ []provider.Tool, _ provider.GenParams) (*provider.EventStream, error) {
	es := provider.NewEventStream(16, nil)
	go func() {
		es.Publish(provider.StreamEvent{Kind: provider.EventTextDelta, Text: "partial"})
		<-ctx.Done()
		es.Finish(ctx.Err())
	}()
	return es, nil
}

type emptyMCP struct{}

func (emptyMCP) Tools() []mcphub.Entry { return nil }
func (emptyMCP) Call(context.Context, string, string, mcphub.CallMeta) (string, bool, error) {
	return "", false, fmt.Errorf("no tools")
}

// ---- harness ----

type testServer struct {
	server *httptest.Server
	store  *store.Store
	db     *sql.DB
	cfg    *config.Store
	auth   *auth.Auth
	engine *engine.Engine
}

var testStatic = fstest.MapFS{
	"index.html":     &fstest.MapFile{Data: []byte("<html>spa</html>")},
	"assets/app.js":  &fstest.MapFile{Data: []byte("console.log(1)")},
	"assets/app.css": &fstest.MapFile{Data: []byte("body{}")},
}

// Stamped into every test server as main.version would be at link time.
const testVersion = "9.9.9-test"

func newTestServer(t *testing.T, prov provider.Provider, authEnabled bool) *testServer {
	t.Helper()
	sqlDB, err := db.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.Migrate(sqlDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := store.NewStore(sqlDB)
	cfgData := config.Config{
		Models: config.ModelsConfig{
			Whitelist:        []string{"m"},
			DefaultChatModel: "m",
		},
		Limits: config.LimitsConfig{UploadMaxFileBytes: 1 << 20, MaxToolIterations: 5, MCPCallTimeoutSeconds: 5},
	}
	if authEnabled {
		cfgData.Auth = config.AuthConfig{Enabled: true, Username: "admin", Password: testPassword}
	}
	cfg, err := config.TestStore(context.Background(), sqlDB, cfgData)
	if err != nil {
		t.Fatalf("config store: %v", err)
	}
	serverCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	eng := engine.New(serverCtx, st, prov, emptyMCP{}, cfg)
	hub := mcphub.New(cfg)
	a := auth.New(cfg)
	srv := New(cfg, st, a, eng, hub, testStatic, testVersion)
	ts := &testServer{
		server: httptest.NewServer(srv.Handler()),
		store:  st,
		db:     sqlDB,
		cfg:    cfg,
		auth:   a,
		engine: eng,
	}
	t.Cleanup(ts.server.Close)
	return ts
}

func (ts *testServer) do(t *testing.T, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, ts.server.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := ts.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rec := httptest.NewRecorder()
	rec.Code = resp.StatusCode
	for k := range resp.Header {
		rec.Header()[k] = resp.Header[k]
	}
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	rec.Body = buf
	return rec
}

func (ts *testServer) createChat(t *testing.T) string {
	t.Helper()
	rec := ts.do(t, "POST", "/api/chats", map[string]any{"model": "m"}, nil)
	if rec.Code != 200 {
		t.Fatalf("create chat: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Chat store.Chat `json:"chat"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Chat.ID
}

func waitForMsg(t *testing.T, st *store.Store, msgID, status string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m, err := st.GetMessage(context.Background(), msgID)
		if err == nil && m.Status == status {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("message %s never reached status %s", msgID, status)
}

// ---- tests ----

func TestCreateChatValidation(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)

	// Malformed JSON → 400.
	req, _ := http.NewRequest("POST", ts.server.URL+"/api/chats", strings.NewReader("{nope"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed body: status = %d", resp.StatusCode)
	}

	// Empty body → default chat, 200.
	rec := ts.do(t, "POST", "/api/chats", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("empty body: %d %s", rec.Code, rec.Body)
	}
}

// Malformed or oversized request bodies are rejected: anything over the
// 1 MiB cap must surface as 413 (not a generic 400), short malformed
// bodies as 400.
func TestOversizedJSONBodyRejected(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)

	// Pure whitespace past the cap: the decoder reads to the limit without
	// ever seeing a JSON value, so the MaxBytesError surfaces as-is.
	body := strings.Repeat(" ", maxJSONBodyBytes+1024)
	req, _ := http.NewRequest("POST", ts.server.URL+"/api/chats", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: status = %d, want 413", resp.StatusCode)
	}

	// Short malformed body stays a plain 400.
	req, _ = http.NewRequest("POST", ts.server.URL+"/api/chats", strings.NewReader("{nope"))
	req.Header.Set("Content-Type", "application/json")
	resp, err = ts.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed body: status = %d, want 400", resp.StatusCode)
	}
}

// Attachments referenced at send time must exist AND belong to the target
// chat: the link query silently affects zero rows for foreign ids, so the
// handler validates up front and rejects with 400.
func TestSendMessageAttachmentOwnership(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)
	chatA := ts.createChat(t)
	chatB := ts.createChat(t)
	ctx := context.Background()

	foreign, err := ts.store.CreateAttachment(ctx, chatA, "a.png", "image", "image/png", 3, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}

	// Attachment of another chat → 400.
	rec := ts.do(t, "POST", "/api/chats/"+chatB+"/messages",
		map[string]any{"content": "hi", "attachment_ids": []string{foreign.ID}}, nil)
	if rec.Code != 400 {
		t.Fatalf("foreign attachment: %d %s", rec.Code, rec.Body)
	}
	// Unknown attachment id → 400.
	rec = ts.do(t, "POST", "/api/chats/"+chatB+"/messages",
		map[string]any{"content": "hi", "attachment_ids": []string{"nope"}}, nil)
	if rec.Code != 400 {
		t.Fatalf("unknown attachment: %d %s", rec.Code, rec.Body)
	}
	// The rejected sends must not have persisted a user message.
	msgs, err := ts.store.ListMessages(ctx, chatB)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("rejected sends persisted %d messages", len(msgs))
	}
	// Valid send with the owning chat's attachment → 200 and linked.
	rec = ts.do(t, "POST", "/api/chats/"+chatA+"/messages",
		map[string]any{"content": "look", "attachment_ids": []string{foreign.ID}}, nil)
	if rec.Code != 200 {
		t.Fatalf("valid send: %d %s", rec.Code, rec.Body)
	}
}

func TestSendMessageValidationAndConflict(t *testing.T) {
	ts := newTestServer(t, blockingProvider{}, false)
	chatID := ts.createChat(t)

	// Nonexistent chat → 404.
	rec := ts.do(t, "POST", "/api/chats/nope/messages", map[string]any{"content": "hi"}, nil)
	if rec.Code != 404 {
		t.Fatalf("nonexistent chat: %d", rec.Code)
	}
	// Empty content → 400.
	rec = ts.do(t, "POST", "/api/chats/"+chatID+"/messages", map[string]any{"content": "  "}, nil)
	if rec.Code != 400 {
		t.Fatalf("empty content: %d", rec.Code)
	}
	// OK send → 200, generation runs (blocking provider keeps it active).
	rec = ts.do(t, "POST", "/api/chats/"+chatID+"/messages", map[string]any{"content": "hi"}, nil)
	if rec.Code != 200 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}
	var sendOut struct {
		ChatID             string `json:"chat_id"`
		AssistantMessageID string `json:"assistant_message_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sendOut); err != nil {
		t.Fatal(err)
	}
	// Second send while the first generation is active → 409, and crucially
	// NO extra unanswered user message may be persisted.
	rec = ts.do(t, "POST", "/api/chats/"+chatID+"/messages", map[string]any{"content": "second"}, nil)
	if rec.Code != 409 {
		t.Fatalf("concurrent send: %d %s", rec.Code, rec.Body)
	}
	msgs, err := ts.store.ListMessages(context.Background(), chatID)
	if err != nil {
		t.Fatal(err)
	}
	userMsgs := 0
	for _, m := range msgs {
		if m.Role == store.RoleUser {
			userMsgs++
		}
	}
	if userMsgs != 1 {
		t.Fatalf("user messages = %d, want 1 (rejected send must not persist)", userMsgs)
	}

	// Stop → 204; stopping again → 404.
	rec = ts.do(t, "DELETE", "/api/chats/"+chatID+"/generation", nil, nil)
	if rec.Code != 204 {
		t.Fatalf("stop: %d", rec.Code)
	}
	waitForMsg(t, ts.store, sendOut.AssistantMessageID, store.StatusStopped)
	rec = ts.do(t, "DELETE", "/api/chats/"+chatID+"/generation", nil, nil)
	if rec.Code != 404 {
		t.Fatalf("second stop: %d", rec.Code)
	}
}

// A queued message needs a running generation: the queue lives in memory on
// the engine's hub, so an idle chat answers 409 and the client falls back to a
// normal send.
func TestQueueEndpoints(t *testing.T) {
	ts := newTestServer(t, blockingProvider{}, false)
	chatID := ts.createChat(t)

	rec := ts.do(t, "POST", "/api/chats/"+chatID+"/queue",
		map[string]any{"kind": "steer", "content": "hi"}, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("idle enqueue: %d %s", rec.Code, rec.Body)
	}
	rec = ts.do(t, "POST", "/api/chats/nope/queue",
		map[string]any{"kind": "steer", "content": "hi"}, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("enqueue on a missing chat: %d %s", rec.Code, rec.Body)
	}
	rec = ts.do(t, "GET", "/api/chats/"+chatID, nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"queue":[]`) {
		t.Fatalf("idle chat must report an empty queue array: %d %s", rec.Code, rec.Body)
	}

	// Hold a generation open so the queue accepts items.
	rec = ts.do(t, "POST", "/api/chats/"+chatID+"/messages", map[string]any{"content": "hi"}, nil)
	if rec.Code != 200 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}

	rec = ts.do(t, "POST", "/api/chats/"+chatID+"/queue",
		map[string]any{"kind": "nudge", "content": "hi"}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad kind: %d %s", rec.Code, rec.Body)
	}
	rec = ts.do(t, "POST", "/api/chats/"+chatID+"/queue",
		map[string]any{"kind": "follow_up", "content": "   "}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty content: %d %s", rec.Code, rec.Body)
	}

	rec = ts.do(t, "POST", "/api/chats/"+chatID+"/queue",
		map[string]any{"kind": "steer", "content": "queued"}, nil)
	if rec.Code != 200 {
		t.Fatalf("enqueue: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"attachments":[]`) {
		t.Fatalf("queue item attachments must be an array: %s", rec.Body)
	}
	var enqueued struct {
		Queue []engine.QueueItem `json:"queue"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &enqueued); err != nil {
		t.Fatal(err)
	}
	if len(enqueued.Queue) != 1 || enqueued.Queue[0].Kind != engine.QueueSteer || enqueued.Queue[0].ID == "" {
		t.Fatalf("enqueue result = %+v", enqueued.Queue)
	}
	qid := enqueued.Queue[0].ID

	rec = ts.do(t, "GET", "/api/chats/"+chatID, nil, nil)
	var loaded struct {
		Queue []engine.QueueItem `json:"queue"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &loaded); err != nil {
		t.Fatal(err)
	}
	if len(loaded.Queue) != 1 || loaded.Queue[0].ID != qid || loaded.Queue[0].Content != "queued" {
		t.Fatalf("chat queue = %+v", loaded.Queue)
	}

	rec = ts.do(t, "DELETE", "/api/chats/"+chatID+"/queue/"+qid, nil, nil)
	if rec.Code != 204 {
		t.Fatalf("dequeue: %d %s", rec.Code, rec.Body)
	}
	rec = ts.do(t, "DELETE", "/api/chats/"+chatID+"/queue/"+qid, nil, nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "queued message not found") {
		t.Fatalf("second dequeue: %d %s", rec.Code, rec.Body)
	}
}

// cancelOnRead cancels the request context the moment the handler reads the
// body: the client is gone right after the claim, like an app killed on a
// slow link.
type cancelOnRead struct {
	strings.Reader
	cancel context.CancelFunc
}

func (c *cancelOnRead) Read(p []byte) (int, error) {
	c.cancel()
	return c.Reader.Read(p)
}

// A client that disconnects after the claim must not strand its message
// (user message persisted, no reply, no generation): persistence runs
// detached from r.Context().
func TestSendMessageSurvivesClientDisconnect(t *testing.T) {
	ts := newTestServer(t, blockingProvider{}, false)
	chatID := ts.createChat(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := &cancelOnRead{cancel: cancel}
	body.Reset(`{"content":"hi"}`)
	req := httptest.NewRequest("POST", "/api/chats/"+chatID+"/messages", body).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ts.server.Config.Handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("send with vanished client: %d %s", rec.Code, rec.Body)
	}
	msgs, err := ts.store.ListMessages(context.Background(), chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Role != store.RoleUser || msgs[1].Status != store.StatusGenerating {
		t.Fatalf("want user message + generating reply, got %d messages", len(msgs))
	}
}

func TestEditMessageClassification(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)
	chatID := ts.createChat(t)
	rec := ts.do(t, "POST", "/api/chats/"+chatID+"/messages", map[string]any{"content": "hi"}, nil)
	if rec.Code != 200 {
		t.Fatalf("send: %d", rec.Code)
	}
	var sendOut struct {
		UserMessage        *store.Message `json:"user_message"`
		AssistantMessageID string         `json:"assistant_message_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sendOut); err != nil {
		t.Fatal(err)
	}
	waitForMsg(t, ts.store, sendOut.AssistantMessageID, store.StatusComplete)

	// Unknown message id → 404.
	rec = ts.do(t, "PATCH", "/api/chats/"+chatID+"/messages/nope", map[string]any{"content": "x"}, nil)
	if rec.Code != 404 {
		t.Fatalf("unknown message: %d", rec.Code)
	}
	// Assistant message → 400 (only user messages editable).
	rec = ts.do(t, "PATCH", "/api/chats/"+chatID+"/messages/"+sendOut.AssistantMessageID, map[string]any{"content": "x"}, nil)
	if rec.Code != 400 {
		t.Fatalf("edit assistant: %d", rec.Code)
	}
	// Empty edit → 400.
	rec = ts.do(t, "PATCH", "/api/chats/"+chatID+"/messages/"+sendOut.UserMessage.ID, map[string]any{"content": ""}, nil)
	if rec.Code != 400 {
		t.Fatalf("empty edit: %d", rec.Code)
	}
	// Valid edit-and-resend → 200 and history truncated.
	rec = ts.do(t, "PATCH", "/api/chats/"+chatID+"/messages/"+sendOut.UserMessage.ID, map[string]any{"content": "edited"}, nil)
	if rec.Code != 200 {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body)
	}
	var editOut struct {
		AssistantMessageID string `json:"assistant_message_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &editOut); err != nil {
		t.Fatal(err)
	}
	waitForMsg(t, ts.store, editOut.AssistantMessageID, store.StatusComplete)
	m, err := ts.store.GetMessage(context.Background(), sendOut.UserMessage.ID)
	if err != nil || m.Content != "edited" {
		t.Fatalf("edited content = %q %v", m.Content, err)
	}
	// The pre-edit assistant message must be gone.
	if _, err := ts.store.GetMessage(context.Background(), sendOut.AssistantMessageID); err == nil {
		t.Fatal("old assistant message survived edit-and-resend")
	}
}

// Editing a message whose reply is still generating must not 409: the running
// generation is stopped and replaced by one started from the edited message.
func TestEditMessageDuringGeneration(t *testing.T) {
	ts := newTestServer(t, blockingProvider{}, false)
	chatID := ts.createChat(t)
	rec := ts.do(t, "POST", "/api/chats/"+chatID+"/messages", map[string]any{"content": "hi"}, nil)
	if rec.Code != 200 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}
	var sendOut struct {
		UserMessage        *store.Message `json:"user_message"`
		AssistantMessageID string         `json:"assistant_message_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sendOut); err != nil {
		t.Fatal(err)
	}
	waitForMsg(t, ts.store, sendOut.AssistantMessageID, store.StatusGenerating)
	if !ts.engine.HasActiveGeneration(chatID) {
		t.Fatal("precondition: generation not active")
	}

	rec = ts.do(t, "PATCH", "/api/chats/"+chatID+"/messages/"+sendOut.UserMessage.ID, map[string]any{"content": "edited"}, nil)
	if rec.Code != 200 {
		t.Fatalf("edit during generation: %d %s", rec.Code, rec.Body)
	}
	var editOut struct {
		AssistantMessageID string `json:"assistant_message_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &editOut); err != nil {
		t.Fatal(err)
	}
	if editOut.AssistantMessageID == sendOut.AssistantMessageID {
		t.Fatal("edit reused the stopped assistant message")
	}
	// The stopped reply is truncated away — not left behind as a `generating`
	// row nobody streams — and its replacement is running.
	if _, err := ts.store.GetMessage(context.Background(), sendOut.AssistantMessageID); err == nil {
		t.Fatal("stopped assistant message survived the edit")
	}
	waitForMsg(t, ts.store, editOut.AssistantMessageID, store.StatusGenerating)
	m, err := ts.store.GetMessage(context.Background(), sendOut.UserMessage.ID)
	if err != nil || m.Content != "edited" {
		t.Fatalf("edited content = %q %v", m.Content, err)
	}
	// Exactly the edited message and its new reply: the canceled generation
	// wrote nothing that outlived the truncation.
	msgs, err := ts.store.ListMessages(context.Background(), chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("messages after edit = %d, want 2", len(msgs))
	}
}

func TestEditMessageAttachments(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)
	chatID := ts.createChat(t)
	rec := ts.do(t, "POST", "/api/chats/"+chatID+"/messages", map[string]any{"content": "look"}, nil)
	if rec.Code != 200 {
		t.Fatalf("send: %d", rec.Code)
	}
	var sendOut struct {
		UserMessage        *store.Message `json:"user_message"`
		AssistantMessageID string         `json:"assistant_message_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sendOut); err != nil {
		t.Fatal(err)
	}
	waitForMsg(t, ts.store, sendOut.AssistantMessageID, store.StatusComplete)
	ctx := context.Background()

	// Link two attachments to the user message.
	a1, err := ts.store.CreateAttachment(ctx, chatID, "a.png", "image", "image/png", 3, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	a2, err := ts.store.CreateAttachment(ctx, chatID, "b.png", "image", "image/png", 3, []byte("y"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a1.ID, a2.ID} {
		if err := ts.store.LinkAttachmentToMessage(ctx, id, sendOut.UserMessage.ID, chatID); err != nil {
			t.Fatal(err)
		}
	}
	url := "/api/chats/" + chatID + "/messages/" + sendOut.UserMessage.ID

	// Keep-list referencing an attachment of another message → 400.
	other, err := ts.store.CreateAttachment(ctx, chatID, "c.png", "image", "image/png", 3, []byte("z"))
	if err != nil {
		t.Fatal(err)
	}
	rec = ts.do(t, "PATCH", url, map[string]any{"content": "x", "attachment_ids": []string{a1.ID, other.ID}}, nil)
	if rec.Code != 400 {
		t.Fatalf("foreign attachment id: %d", rec.Code)
	}

	// Remove a1, keep a2 → 200, a1 blob gone, a2 intact.
	rec = ts.do(t, "PATCH", url, map[string]any{"content": "edited", "attachment_ids": []string{a2.ID}}, nil)
	if rec.Code != 200 {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body)
	}
	var editOut struct {
		AssistantMessageID string `json:"assistant_message_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &editOut); err != nil {
		t.Fatal(err)
	}
	waitForMsg(t, ts.store, editOut.AssistantMessageID, store.StatusComplete)
	if _, err := ts.store.GetAttachment(ctx, a1.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("removed attachment should be gone, got %v", err)
	}
	if _, err := ts.store.GetAttachment(ctx, a2.ID); err != nil {
		t.Fatalf("kept attachment missing: %v", err)
	}

	// Empty content is fine while an attachment remains.
	rec = ts.do(t, "PATCH", url, map[string]any{"content": "", "attachment_ids": []string{a2.ID}}, nil)
	if rec.Code != 200 {
		t.Fatalf("empty content with attachment: %d %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &editOut); err != nil {
		t.Fatal(err)
	}
	waitForMsg(t, ts.store, editOut.AssistantMessageID, store.StatusComplete)

	// Empty content AND empty keep-list → 400.
	rec = ts.do(t, "PATCH", url, map[string]any{"content": "", "attachment_ids": []string{}}, nil)
	if rec.Code != 400 {
		t.Fatalf("empty content and no attachments: %d", rec.Code)
	}
}

func TestRegenerate(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)
	chatID := ts.createChat(t)

	// No assistant message yet → 404.
	rec := ts.do(t, "POST", "/api/chats/"+chatID+"/regenerate", nil, nil)
	if rec.Code != 404 {
		t.Fatalf("regenerate empty chat: %d", rec.Code)
	}

	rec = ts.do(t, "POST", "/api/chats/"+chatID+"/messages", map[string]any{"content": "hi"}, nil)
	var sendOut struct {
		AssistantMessageID string `json:"assistant_message_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sendOut)
	waitForMsg(t, ts.store, sendOut.AssistantMessageID, store.StatusComplete)

	rec = ts.do(t, "POST", "/api/chats/"+chatID+"/regenerate", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("regenerate: %d %s", rec.Code, rec.Body)
	}
	var regenOut struct {
		AssistantMessageID string `json:"assistant_message_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &regenOut)
	waitForMsg(t, ts.store, regenOut.AssistantMessageID, store.StatusComplete)
	if _, err := ts.store.GetMessage(context.Background(), sendOut.AssistantMessageID); err == nil {
		t.Fatal("old assistant message survived regenerate")
	}
}

func TestAuthMiddlewareGating(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, true)

	// No credentials → 401.
	rec := ts.do(t, "GET", "/api/chats", nil, nil)
	if rec.Code != 401 {
		t.Fatalf("unauthenticated: %d", rec.Code)
	}

	// Login to get a JWT.
	login := ts.do(t, "POST", "/api/auth/login", map[string]any{"username": "admin", "password": "pw"}, nil)
	if login.Code != 200 {
		t.Fatalf("login: %d %s", login.Code, login.Body)
	}
	var loginOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &loginOut); err != nil || loginOut.Token == "" {
		t.Fatalf("no token in login response: %v %s", err, login.Body)
	}
	token := loginOut.Token

	// Bearer path.
	rec = ts.do(t, "GET", "/api/auth/me", nil, map[string]string{"Authorization": "Bearer " + token})
	if rec.Code != 200 {
		t.Fatalf("bearer auth: %d", rec.Code)
	}

	// ?token= is accepted on GET routes (EventSource, <img>); non-GET
	// requests must use the Bearer header.
	rec = ts.do(t, "GET", "/api/chats?token="+token, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("token on GET route: %d", rec.Code)
	}
	rec = ts.do(t, "POST", "/api/chats?token="+token, map[string]any{}, nil)
	if rec.Code != 401 {
		t.Fatalf("token on POST route: %d", rec.Code)
	}

	// Rate limiting: ~5 rapid failures.
	for i := 0; i < 6; i++ {
		login = ts.do(t, "POST", "/api/auth/login", map[string]any{"username": "admin", "password": "bad"}, nil)
	}
	if login.Code != 429 {
		t.Fatalf("rate limit: %d", login.Code)
	}
}

func TestSPAFallbackAndCacheHeaders(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)

	rec := ts.do(t, "GET", "/", nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "spa") {
		t.Fatalf("index: %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("index cache-control = %q", cc)
	}
	// Client-side route falls back to index.html.
	rec = ts.do(t, "GET", "/c/some-chat-id", nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "spa") {
		t.Fatalf("spa fallback: %d", rec.Code)
	}
	// Hashed assets are immutable.
	rec = ts.do(t, "GET", "/assets/app.js", nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("asset: %d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	// Unknown /api route → 404 JSON, not the SPA.
	rec = ts.do(t, "GET", "/api/definitely-not-a-route", nil, nil)
	if rec.Code != 404 || !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("api 404: %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

// API JSON responses must opt out of HTTP caching: /api/config mirrors the
// live config store, which can change at any time, and a cached copy leaves
// the client showing a stale model whitelist.
func TestAPIJSONResponsesAreNoStore(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, true)

	rec := ts.do(t, "POST", "/api/auth/login", map[string]any{"username": "admin", "password": "pw"}, nil)
	if rec.Code != 200 {
		t.Fatalf("login: %d", rec.Code)
	}
	var loginOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &loginOut); err != nil || loginOut.Token == "" {
		t.Fatalf("no token in login response: %v %s", err, rec.Body)
	}

	rec = ts.do(t, "GET", "/api/config", nil, map[string]string{"Authorization": "Bearer " + loginOut.Token})
	if rec.Code != 200 {
		t.Fatalf("config: %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("config cache-control = %q, want no-store", cc)
	}
}

// sse opens an SSE connection and returns the response once the headers have
// flushed — by then the server-side subscription is registered, so events
// published afterwards cannot be missed.
func (ts *testServer) sse(t *testing.T, path string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", ts.server.URL+path, nil)
	resp, err := ts.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}
	return resp
}

// readSSE accumulates events off an SSE body until want shows up (each event
// is its own flushed write, so one Read is not enough).
func readSSE(body io.Reader, want string) string {
	buf := make([]byte, 4096)
	got := ""
	for i := 0; i < 10 && !strings.Contains(got, want); i++ {
		n, err := body.Read(buf)
		got += string(buf[:n])
		if err != nil {
			break
		}
	}
	return got
}

func TestPinChat(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)
	chatID := ts.createChat(t)

	// Subscribe first so the pin broadcast is captured.
	resp := ts.sse(t, "/api/stream")
	defer resp.Body.Close()

	listPinned := func() []store.Chat {
		t.Helper()
		rec := ts.do(t, "GET", "/api/chats", nil, nil)
		var out struct {
			Pinned []store.Chat `json:"pinned"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Pinned
	}

	// Pin: broadcast carries the full chat (pinned:true) and the list moves it
	// into the pinned section.
	if rec := ts.do(t, "PATCH", "/api/chats/"+chatID, map[string]any{"pinned": true}, nil); rec.Code != 200 {
		t.Fatalf("pin: %d %s", rec.Code, rec.Body)
	}
	got := readSSE(resp.Body, `"type":"chat_updated"`)
	if !strings.Contains(got, `"chat_id":"`+chatID+`"`) || !strings.Contains(got, `"pinned":true`) {
		t.Fatalf("pin broadcast missing chat_id/pinned: %q", got)
	}
	if p := listPinned(); len(p) != 1 || p[0].ID != chatID || !p[0].Pinned {
		t.Fatalf("pinned list wrong after pin: %+v", p)
	}

	// Unpin: gone from the pinned section.
	if rec := ts.do(t, "PATCH", "/api/chats/"+chatID, map[string]any{"pinned": false}, nil); rec.Code != 200 {
		t.Fatalf("unpin: %d %s", rec.Code, rec.Body)
	}
	if p := listPinned(); len(p) != 0 {
		t.Fatalf("pinned list should be empty after unpin: %+v", p)
	}
}

func TestSSEIdleEvent(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)
	chatID := ts.createChat(t)

	resp := ts.sse(t, "/api/stream?chat="+chatID)
	defer resp.Body.Close()
	// The merged stream opens with the global snapshot, then the subscribed
	// chat's "idle" (no generation running).
	if got := readSSE(resp.Body, `"type":"idle"`); !strings.Contains(got, `"type":"idle"`) {
		t.Fatalf("no idle event: %q", got)
	}
}

func TestStreamPublishesTitleEvents(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)

	resp := ts.sse(t, "/api/stream")
	defer resp.Body.Close()
	ts.engine.PublishTitle("chat-1", "Generated Title")
	got := readSSE(resp.Body, `"title":"Generated Title"`)
	if !strings.Contains(got, `"chat_id":"chat-1"`) || !strings.Contains(got, `"title":"Generated Title"`) {
		t.Fatalf("title event not received: %q", got)
	}
}

// The ONE connection per tab carries both halves: the open chat's deltas
// (stamped with its chat_id, which is how the client routes them) and, on a
// second connection with no chat subscribed — another tab sitting on the
// home view — the lifecycle events for that same chat.
func TestMergedStreamCarriesGeneration(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)
	chatID := ts.createChat(t)

	chatTab := ts.sse(t, "/api/stream?chat="+chatID)
	defer chatTab.Body.Close()
	homeTab := ts.sse(t, "/api/stream")
	defer homeTab.Body.Close()

	if rec := ts.do(t, "POST", "/api/chats/"+chatID+"/messages", map[string]any{"content": "hi"}, nil); rec.Code != 200 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}

	got := readSSE(chatTab.Body, `"type":"done"`)
	for _, want := range []string{`"type":"generation_started"`, `"type":"delta"`, `"content":"answer"`, `"type":"done"`, `"chat_id":"` + chatID + `"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("chat half missing %s: %q", want, got)
		}
	}
	// The home-view tab sees the same generation as sidebar lifecycle events.
	got = readSSE(homeTab.Body, `"type":"done"`)
	if !strings.Contains(got, `"type":"generation_started"`) || !strings.Contains(got, `"chat_id":"`+chatID+`"`) {
		t.Fatalf("global half missed the lifecycle events: %q", got)
	}
	if strings.Contains(got, `"type":"delta"`) {
		t.Fatalf("global half must not carry deltas: %q", got)
	}
}

// postFiles uploads files to a chat's attachment route: the status, the raw
// body (a rejection's message) and the stored metas on success.
func (ts *testServer) postFiles(chatID string, files map[string][]byte) (int, []byte, []*store.AttachmentMeta) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for name, data := range files {
		fw, err := mw.CreateFormFile("files", name)
		if err != nil {
			panic(err)
		}
		if _, err := fw.Write(data); err != nil {
			panic(err)
		}
	}
	mw.Close()
	req, _ := http.NewRequest("POST", ts.server.URL+"/api/chats/"+chatID+"/attachments", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := ts.server.Client().Do(req)
	if err != nil {
		panic(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out struct {
		Attachments []*store.AttachmentMeta `json:"attachments"`
	}
	_ = json.Unmarshal(body, &out)
	return resp.StatusCode, body, out.Attachments
}

func TestUploadValidation(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)
	chatID := ts.createChat(t)

	// Text file → 200.
	if code, body, _ := ts.postFiles(chatID, map[string][]byte{"notes.md": []byte("# hi\n")}); code != 200 {
		t.Fatalf("text upload: %d %s", code, body)
	}
	// Binary junk → 415.
	if code, _, _ := ts.postFiles(chatID, map[string][]byte{"x.bin": {0x00, 0x01, 0x02}}); code != 415 {
		t.Fatalf("binary upload: %d", code)
	}
	// An extension nothing converts → 415, decided by the name alone: no byte
	// of it is sniffed.
	if code, _, _ := ts.postFiles(chatID, map[string][]byte{"scan.tiff": {0x49, 0x49, 0x2a, 0x00}}); code != 415 {
		t.Fatalf("tiff upload: %d", code)
	}
	// Too many files → 400.
	files := map[string][]byte{}
	for i := 0; i < maxUploadFiles+1; i++ {
		files[fmt.Sprintf("f%d.txt", i)] = []byte("x")
	}
	if code, _, _ := ts.postFiles(chatID, files); code != 400 {
		t.Fatalf("too many files: %d", code)
	}
	// Oversize text file → 413 (config cap is 1 MiB in this harness).
	if code, _, _ := ts.postFiles(chatID, map[string][]byte{"big.txt": bytes.Repeat([]byte("x"), (1<<20)+1)}); code != 413 {
		t.Fatalf("oversize upload: %d", code)
	}
	// Mixed batch: a valid file plus binary junk. Map iteration order is
	// unspecified, but either way no attachment may survive: when the valid
	// file is processed first the rollback must delete it, when the junk is
	// processed first nothing was stored yet.
	if code, _, _ := ts.postFiles(chatID, map[string][]byte{"ok.txt": []byte("keep me"), "junk.bin": {0x00, 0x01, 0x02}}); code != 415 {
		t.Fatalf("mixed batch: %d", code)
	}
	var n int
	if err := ts.db.QueryRow("SELECT COUNT(*) FROM attachments WHERE chat_id = ?", chatID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 { // only the text upload may remain
		t.Fatalf("attachments left behind = %d, want 1 (failed batch must roll back)", n)
	}
}

// silenceWAV is a quarter second of 8 kHz mono silence: the smallest real
// audio an upload can carry, and enough for the conversion this path runs.
func silenceWAV() []byte {
	const samples = 2000
	b := make([]byte, 44+2*samples)
	copy(b, "RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00"+
		"\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
	binary.LittleEndian.PutUint32(b[40:], 2*samples)
	return b
}

func testJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// An upload is stored as its conversion, never as it arrived: every picture
// lands as a JPEG under a .jpg name and every recording as a mono MP3 under
// .mp3. Both need the ffmpeg the image ships.
func TestUploadConversion(t *testing.T) {
	if _, err := exec.LookPath(media.Binary()); err != nil {
		t.Skipf("no %s on PATH", media.Binary())
	}
	// A private work directory: `go test ./...` runs packages in parallel and
	// every one that converts writes into the same TMPDIR.
	t.Setenv("TMPDIR", t.TempDir())
	ts := newTestServer(t, quickProvider{}, false)
	chatID := ts.createChat(t)
	stored := func(t *testing.T, name string, data []byte) *store.AttachmentMeta {
		t.Helper()
		code, body, metas := ts.postFiles(chatID, map[string][]byte{name: data})
		if code != 200 {
			t.Fatalf("upload %s: %d %s", name, code, body)
		}
		return metas[0]
	}

	jpg := stored(t, "photo.jpeg", testJPEG(t, 40, 30))
	if jpg.Kind != "image" || jpg.Mime != "image/jpeg" || jpg.Filename != "photo.jpg" {
		t.Fatalf("jpeg stored as %q %s/%s, want photo.jpg image/image/jpeg",
			jpg.Filename, jpg.Kind, jpg.Mime)
	}
	if got, err := ts.store.GetAttachment(context.Background(), jpg.ID); err != nil {
		t.Fatal(err)
	} else if !bytes.HasPrefix(got.Data, []byte{0xff, 0xd8}) {
		t.Fatalf("stored bytes are %x, want a JPEG", got.Data[:2])
	}

	wav := stored(t, "memo.wav", silenceWAV())
	if wav.Kind != "file" || wav.Mime != "audio/mpeg" || wav.Filename != "memo.mp3" {
		t.Fatalf("wav stored as %q %s/%s, want memo.mp3 file/audio/mpeg",
			wav.Filename, wav.Kind, wav.Mime)
	}
	if got, err := ts.store.GetAttachment(context.Background(), wav.ID); err != nil {
		t.Fatal(err)
	} else if !(bytes.HasPrefix(got.Data, []byte("ID3")) ||
		got.Data[0] == 0xff && got.Data[1]&0xe0 == 0xe0) {
		t.Fatalf("stored bytes are %x, want an MP3", got.Data[:2])
	}

	// A name that lies is the conversion's to reject, not the classifier's.
	if code, _, _ := ts.postFiles(chatID, map[string][]byte{"liar.png": {0x50, 0x4b, 0x03, 0x04}}); code != 415 {
		t.Fatalf("a zip named .png: %d, want 415", code)
	}
	// The work directory is empty again: nothing the app touched survives.
	if entries, err := os.ReadDir(filepath.Join(os.TempDir(), "chattoneko-media")); err != nil || len(entries) > 0 {
		t.Fatalf("%d temp files left behind", len(entries))
	}
}

func TestGetAttachmentServing(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)
	chatID := ts.createChat(t)
	meta, err := ts.store.CreateAttachment(context.Background(), chatID, "n.txt", "text", "text/plain", 5, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	rec := ts.do(t, "GET", "/api/attachments/"+meta.ID, nil, nil)
	if rec.Code != 200 || rec.Body.String() != "hello" {
		t.Fatalf("attachment: %d %q", rec.Code, rec.Body.String())
	}
	if cl := rec.Header().Get("Content-Length"); cl != "5" {
		t.Fatalf("content-length = %q", cl)
	}
	// Range request works (http.ServeContent).
	rec = ts.do(t, "GET", "/api/attachments/"+meta.ID, nil, map[string]string{"Range": "bytes=1-3"})
	if rec.Code != 206 || rec.Body.String() != "ell" {
		t.Fatalf("range: %d %q", rec.Code, rec.Body.String())
	}
	// Unknown id → 404.
	rec = ts.do(t, "GET", "/api/attachments/nope", nil, nil)
	if rec.Code != 404 {
		t.Fatalf("unknown attachment: %d", rec.Code)
	}

	// A binary attachment is a download, never a render: the stored mime is
	// ignored (a tool-created .html must not execute in the app's origin) and
	// Content-Disposition carries the real name.
	bin, err := ts.store.CreateAttachment(context.Background(), chatID, "page.html", "file", "text/html", 5, []byte("<html"))
	if err != nil {
		t.Fatal(err)
	}
	rec = ts.do(t, "GET", "/api/attachments/"+bin.ID, nil, nil)
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("binary content-type = %q, want octet-stream", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, "page.html") {
		t.Fatalf("content-disposition = %q, want an attachment with the filename", cd)
	}

	// Audio is the one binary served under its stored mime: the chat's inline
	// <audio> player needs a real type (Safari refuses octet-stream). It stays
	// a download by disposition.
	aud, err := ts.store.CreateAttachment(context.Background(), chatID, "voice.webm", "file", "audio/webm", 4, []byte{0x1a, 0x45, 0xdf, 0xa3})
	if err != nil {
		t.Fatal(err)
	}
	rec = ts.do(t, "GET", "/api/attachments/"+aud.ID, nil, nil)
	if ct := rec.Header().Get("Content-Type"); ct != "audio/webm" {
		t.Fatalf("audio content-type = %q, want audio/webm", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Fatalf("audio content-disposition = %q, want an attachment", cd)
	}
}

// A model that can't take text input can't drive a chat, so /api/config drops
// it from the whitelist the picker renders — and so is a legacy row on a route
// that is not /chat/completions (an audio model whitelisted before those became
// free-standing ids), which must stay hidden rather than read back as a chat
// model. Models with no stored metadata keep the chat + text defaults and stay.
func TestGetConfigHidesNonTextModels(t *testing.T) {
	ts := newTestServer(t, quickProvider{}, false)
	whitelist := []string{"m", "vision", "plain", "whisper"}
	metas := []config.ModelMeta{
		{ModelID: "vision", InputModality: []string{"image"}},
		{ModelID: "whisper"},
	}
	if _, err := ts.cfg.Update(context.Background(), config.Patch{
		Models: &config.ModelsPatch{Whitelist: &whitelist, Metas: &metas},
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	// No patch can produce a non-chat row any more (SanitizeMeta coerces an
	// unknown endpoint to chat), so the legacy shape goes in the way an upgrade
	// leaves it: straight into the table.
	if _, err := ts.db.ExecContext(context.Background(),
		`UPDATE models SET endpoint = 'transcription' WHERE model_id = 'whisper'`); err != nil {
		t.Fatalf("legacy row: %v", err)
	}
	rec := ts.do(t, "GET", "/api/config", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("config: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Models struct {
			Whitelist []string `json:"whitelist"`
		} `json:"models"`
		ModelInfo []config.ModelMeta `json:"model_info"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if want := []string{"m", "plain"}; !slices.Equal(out.Models.Whitelist, want) {
		t.Fatalf("whitelist = %v, want %v", out.Models.Whitelist, want)
	}
	// The metadata still reports every model so the settings UI can fix it.
	if len(out.ModelInfo) != 4 {
		t.Fatalf("model_info = %d entries, want 4", len(out.ModelInfo))
	}
}

// The read-aloud route synthesizes one stored message and streams the mp3
// straight back: nothing is persisted, because the audio is a rendering of text
// the database already holds (the speak tool's recording, which IS part of the
// conversation, is the other path and stores its file).
func TestSpeechStreamsMessageAudio(t *testing.T) {
	mp3 := []byte("ID3\x04\x00\x00\x00\x00\x00\x00")
	var got struct{ path, model, input, voice string }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct{ Model, Input, Voice string }
		_ = json.Unmarshal(body, &req)
		got.path, got.model, got.input, got.voice = r.URL.Path, req.Model, req.Input, req.Voice
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(mp3)
	}))
	defer upstream.Close()

	ts := newTestServer(t, quickProvider{}, false)
	if _, err := ts.cfg.Update(context.Background(), patchFromMap(t, map[string]any{
		"provider": map[string]any{"base_url": upstream.URL, "api_key": "sk-test"},
		"models":   map[string]any{"default_speech_model": "tts-1", "speech_voice": "alloy"},
	})); err != nil {
		t.Fatalf("configure: %v", err)
	}
	chat, err := ts.store.CreateChat(context.Background(), "m", store.GenParams{}, nil)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	msg, err := ts.store.CreateMessage(context.Background(), store.NewMessageParams{
		ChatID: chat.ID, Role: "assistant", Status: "complete", Content: "Good morning.",
	})
	if err != nil {
		t.Fatalf("message: %v", err)
	}

	rec := ts.do(t, "POST", "/api/speech", map[string]string{"message_id": msg.ID}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/mpeg" {
		t.Errorf("content-type = %q, want audio/mpeg", ct)
	}
	if !bytes.Equal(rec.Body.Bytes(), mp3) {
		t.Errorf("body = %q, want the provider's audio", rec.Body.Bytes())
	}
	if got.path != "/audio/speech" {
		t.Errorf("POSTed to %q, want /audio/speech", got.path)
	}
	if got.model != "tts-1" || got.voice != "alloy" || got.input != "Good morning." {
		t.Errorf("upstream saw model %q voice %q input %q", got.model, got.voice, got.input)
	}
	atts, err := ts.store.ListAttachmentsByMessage(context.Background(), msg.ID)
	if err != nil {
		t.Fatalf("attachments: %v", err)
	}
	if len(atts) != 0 {
		t.Errorf("stored %d attachments, want the audio kept out of the database", len(atts))
	}
}
