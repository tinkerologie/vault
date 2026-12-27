package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	destintake "github.com/tinkerologie/vault/internal/destinations"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/notify"
	"github.com/tinkerologie/vault/internal/outbound/outboundtest"
	"github.com/tinkerologie/vault/internal/replication"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/ws"
)

const testDiscordWebhook = "https://discord.com/api/webhooks/999/secret-mcp-token-xyz"

func setupNotificationMCPTest(t *testing.T, readOnly bool, env notify.Env) (*mcp.ClientSession, *MCPServer, *db.DB) {
	t.Helper()

	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("opening db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	database.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))

	hub := ws.NewHub()
	go hub.Run()

	r := runner.New(database, hub, nil)
	srv := New(database, r, jobintake.New(database, r, nil, nil, nil), destintake.New(database, r, nil, nil), replication.NewSources(database, r, nil, nil), Config{
		Version:   "test-version",
		ReadOnly:  readOnly,
		NotifyEnv: env,
	})

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = srv.Server().Run(ctx, serverTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "vault-notify-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connecting client: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session, srv, database
}

func TestMCPListNotificationChannelsMatchesRESTAndMasksSecrets(t *testing.T) {
	session, _, d := setupNotificationMCPTest(t, false, notify.Env{})
	ctx := context.Background()

	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name:   "local",
		Type:   "local",
		Config: `{"path":"/tmp/vault-notify"}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := d.CreateNotificationChannel(db.NotificationChannel{
		Name:               "Ops Discord",
		Type:               "discord",
		Enabled:            true,
		Events:             []string{"backup.failure", "anomaly"},
		MinAnomalySeverity: "warning",
		Config:             `{"webhook_url":"` + testDiscordWebhook + `","bot_username":"VaultBot"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := []int64{ch.ID}
	if _, _, err := d.CreateJobWithItems(ctx, db.Job{
		Name:                   "Nightly",
		StorageDestID:          destID,
		Enabled:                true,
		NotificationChannelIDs: &ids,
	}, nil, nil); err != nil {
		t.Fatal(err)
	}

	// Compare MCP response directly against REST GET /api/v1/notifications/channels.
	restH := handlers.NewNotificationHandler(d)
	w := httptest.NewRecorder()
	restH.List(w, httptest.NewRequest(http.MethodGet, "/api/v1/notifications/channels", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("REST List = %d: %s", w.Code, w.Body.String())
	}

	mcpRaw := callTool(t, session, ctx, "list_notification_channels", map[string]any{})
	if strings.Contains(mcpRaw, "secret-mcp-token-xyz") {
		t.Fatalf("list_notification_channels leaked webhook token: %s", mcpRaw)
	}
	if !strings.Contains(mcpRaw, credentials.RedactionMarker) {
		t.Fatalf("list_notification_channels missing redaction marker: %s", mcpRaw)
	}

	var restList, mcpList []handlers.ChannelResponse
	if err := json.Unmarshal(w.Body.Bytes(), &restList); err != nil {
		t.Fatalf("decode REST list: %v", err)
	}
	if err := json.Unmarshal([]byte(mcpRaw), &mcpList); err != nil {
		t.Fatalf("decode MCP list: %v", err)
	}
	restJSON, _ := json.Marshal(restList)
	mcpJSON, _ := json.Marshal(mcpList)
	if string(restJSON) != string(mcpJSON) {
		t.Fatalf("MCP list != REST list:\nMCP:  %s\nREST: %s", mcpJSON, restJSON)
	}
	if len(mcpList) != 2 || mcpList[1].JobCount != 1 {
		t.Fatalf("unexpected list: %+v", mcpList)
	}
}

func TestMCPTestNotificationChannelSuccessFailureLockedAndSchema(t *testing.T) {
	var hits atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusNoContent)

	fakeDiscord := outboundtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
	}), map[string]string{"discord.com": "162.159.128.233"})

	env := notify.Env{
		Outbound: fakeDiscord.Options(),
		Unraid:   func(string, string, string, notify.Importance) error { return nil },
	}
	session, _, d := setupNotificationMCPTest(t, false, env)
	ctx := context.Background()

	// Verify input schemas accept no config or destination fields.
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		switch tool.Name {
		case "list_notification_channels":
			data, _ := json.Marshal(tool.InputSchema)
			var schema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			}
			_ = json.Unmarshal(data, &schema)
			if len(schema.Properties) != 0 {
				t.Errorf("list_notification_channels must take no inputs, got %s", data)
			}
		case "test_notification_channel":
			data, _ := json.Marshal(tool.InputSchema)
			var schema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			}
			_ = json.Unmarshal(data, &schema)
			if len(schema.Properties) != 1 || schema.Properties["id"] == nil {
				t.Errorf("test_notification_channel must only accept id, got %s", data)
			}
		}
	}

	ch, err := d.CreateNotificationChannel(db.NotificationChannel{
		Name:    "Ops",
		Type:    "discord",
		Enabled: true,
		Events:  []string{"backup.failure"},
		Config:  `{"webhook_url":"` + testDiscordWebhook + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Successful test records last_sent_at and clears last_error.
	okRaw := callTool(t, session, ctx, "test_notification_channel", map[string]any{"id": ch.ID})
	var okResp map[string]any
	if err := json.Unmarshal([]byte(okRaw), &okResp); err != nil {
		t.Fatal(err)
	}
	if okResp["success"] != true || okResp["message"] != "Test notification sent" {
		t.Fatalf("success resp = %v", okResp)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
	saved, err := d.GetNotificationChannel(ch.ID)
	if err != nil || saved.LastSentAt == nil || saved.LastError != "" {
		t.Fatalf("after success: last_sent_at=%v last_error=%q err=%v", saved.LastSentAt, saved.LastError, err)
	}

	// 2. Provider failure returns sanitised error (no webhook secret) and records last_error.
	status.Store(http.StatusInternalServerError)
	failRaw := callTool(t, session, ctx, "test_notification_channel", map[string]any{"id": ch.ID})
	if strings.Contains(failRaw, "secret-mcp-token-xyz") || strings.Contains(failRaw, "discord.com") {
		t.Fatalf("failure response leaked secret or URL: %s", failRaw)
	}
	var failResp map[string]any
	if err := json.Unmarshal([]byte(failRaw), &failResp); err != nil {
		t.Fatal(err)
	}
	if failResp["success"] != false || !strings.HasPrefix(failResp["error"].(string), "Test notification failed:") {
		t.Fatalf("failure resp = %v", failResp)
	}
	saved, err = d.GetNotificationChannel(ch.ID)
	if err != nil || saved.LastError == "" || saved.LastErrorAt == nil {
		t.Fatalf("after failure: last_error=%q last_error_at=%v err=%v", saved.LastError, saved.LastErrorAt, err)
	}
	prevErr := saved.LastError

	// 3. Credentials Locked: swap credential key so stored config stays sealed.
	d.SetCredentialKey([]byte("fedcba9876543210fedcba9876543210"))
	hitsBeforeLocked := hits.Load()
	lockedRaw := callTool(t, session, ctx, "test_notification_channel", map[string]any{"id": ch.ID})
	var lockedResp map[string]any
	if err := json.Unmarshal([]byte(lockedRaw), &lockedResp); err != nil {
		t.Fatal(err)
	}
	if lockedResp["success"] != false || lockedResp["credentials_locked"] != true {
		t.Fatalf("locked resp = %v", lockedResp)
	}
	if hits.Load() != hitsBeforeLocked {
		t.Fatalf("locked channel should not make outbound request")
	}
	// Delivery status unchanged when locked.
	saved, _ = d.GetNotificationChannel(ch.ID)
	if saved.LastError != prevErr {
		t.Fatalf("locked test overwrote last_error: %q != %q", saved.LastError, prevErr)
	}

	// 4. Invalid ID and missing channel return MCP errors.
	if r := callToolRaw(t, session, ctx, "test_notification_channel", map[string]any{"id": 0}); !r.IsError {
		t.Fatalf("id=0 expected error, got %+v", r.Content)
	}
	if r := callToolRaw(t, session, ctx, "test_notification_channel", map[string]any{"id": 99999}); !r.IsError {
		t.Fatalf("missing channel expected error, got %+v", r.Content)
	}
}

func TestMCPTestNotificationChannelRateLimit(t *testing.T) {
	var hits atomic.Int32
	env := notify.Env{
		Unraid: func(string, string, string, notify.Importance) error {
			hits.Add(1)
			return nil
		},
	}
	session, srv, d := setupNotificationMCPTest(t, false, env)
	ctx := context.Background()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	srv.notifyTestLimiter.now = func() time.Time { return now }

	// Built-in Unraid channel exists with ID 1.
	channels, err := d.ListNotificationChannels()
	if err != nil || len(channels) == 0 {
		t.Fatalf("expected built-in channel, err=%v", err)
	}
	chID := channels[0].ID

	for i := range handlers.ChannelTestRatePerMinute {
		r := callToolRaw(t, session, ctx, "test_notification_channel", map[string]any{"id": chID})
		if r.IsError {
			t.Fatalf("call %d unexpectedly failed: %+v", i+1, r.Content)
		}
	}
	if int(hits.Load()) != handlers.ChannelTestRatePerMinute {
		t.Fatalf("hits = %d, want %d", hits.Load(), handlers.ChannelTestRatePerMinute)
	}

	// 11th call within the same minute is rejected without invoking the provider.
	r := callToolRaw(t, session, ctx, "test_notification_channel", map[string]any{"id": chID})
	if !r.IsError {
		t.Fatalf("call %d should be rate limited, got %+v", handlers.ChannelTestRatePerMinute+1, r.Content)
	}
	if int(hits.Load()) != handlers.ChannelTestRatePerMinute {
		t.Fatalf("rate-limited call still invoked provider: hits=%d", hits.Load())
	}

	// Advancing the clock past 1 minute resets the window.
	now = now.Add(time.Minute + time.Second)
	r = callToolRaw(t, session, ctx, "test_notification_channel", map[string]any{"id": chID})
	if r.IsError {
		t.Fatalf("call after rate-limit window failed: %+v", r.Content)
	}
}

func TestMCPNotificationToolsReadOnlyAndAssistantKeyGating(t *testing.T) {
	// Read-only mode: list_notification_channels is available, test_notification_channel is absent.
	roSession, srv, _ := setupNotificationMCPTest(t, true, notify.Env{})
	ctx := context.Background()

	tools, err := roSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make(map[string]bool, len(tools.Tools))
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	if !names["list_notification_channels"] {
		t.Errorf("ReadOnly mode must expose list_notification_channels")
	}
	if names["test_notification_channel"] {
		t.Errorf("ReadOnly mode must NOT expose test_notification_channel")
	}
	raw := callTool(t, roSession, ctx, "list_notification_channels", map[string]any{})
	var list []handlers.ChannelResponse
	if err := json.Unmarshal([]byte(raw), &list); err != nil || len(list) == 0 {
		t.Fatalf("ReadOnly list_notification_channels = %s (err %v)", raw, err)
	}

	// Assistant Key transport must NOT expose test_notification_channel.
	entry := srv.assistantTransport(1, "digest", "", func() bool { return true })
	if entry == nil {
		t.Fatal("expected assistant transport")
	}
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	actx, acancel := context.WithCancel(context.Background())
	t.Cleanup(acancel)
	go func() {
		_ = entry.server.Run(actx, serverTransport)
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "assistant-test", Version: "1.0.0"}, nil)
	assistantSession, err := client.Connect(actx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connect assistant: %v", err)
	}
	t.Cleanup(func() { assistantSession.Close() })

	atools, err := assistantSession.ListTools(actx, nil)
	if err != nil {
		t.Fatalf("assistant ListTools: %v", err)
	}
	for _, tool := range atools.Tools {
		if tool.Name == "test_notification_channel" {
			t.Errorf("Assistant Key transport must NOT expose test_notification_channel")
		}
	}
}
