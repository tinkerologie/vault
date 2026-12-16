package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
)

// slidingWindowLimiter enforces at most limit calls within any rolling window.
type slidingWindowLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	now    func() time.Time
	hits   []time.Time
}

func newSlidingWindowLimiter(limit int, window time.Duration) *slidingWindowLimiter {
	return &slidingWindowLimiter{
		limit:  limit,
		window: window,
		now:    time.Now,
	}
}

func (l *slidingWindowLimiter) Allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cutoff := now.Add(-l.window)
	keep := l.hits[:0]
	for _, t := range l.hits {
		if t.After(cutoff) {
			keep = append(keep, t)
		}
	}
	l.hits = keep
	if len(l.hits) >= l.limit {
		return false
	}
	l.hits = append(l.hits, now)
	return true
}

type listNotificationChannelsInput struct{}

func (s *MCPServer) addListNotificationChannelsTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name: "list_notification_channels",
		Description: "List all configured Notification Channels with their provider, enabled state, subscribed events, " +
			"delivery status (last_sent_at, last_error, last_error_at), credentials_locked flag, and warnings. " +
			"All secrets are always masked.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ listNotificationChannelsInput) (*mcp.CallToolResult, any, error) {
		channels, err := handlers.ListNotificationChannels(s.db)
		if err != nil {
			return nil, nil, fmt.Errorf("listing notification channels: %w", err)
		}
		r, _ := textResult(channels)
		return r, nil, nil
	})
}

type testNotificationChannelInput struct {
	ID int64 `json:"id" jsonschema:"ID of the saved Notification Channel to test"`
}

func (s *MCPServer) addTestNotificationChannelTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name: "test_notification_channel",
		Description: "Send a test notification through a saved Notification Channel by ID and record its delivery status. " +
			"Accepts only the saved channel ID (no config or destination override) and is rate limited.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input testNotificationChannelInput) (*mcp.CallToolResult, any, error) {
		if input.ID < 1 {
			return nil, nil, fmt.Errorf("id is required and must be positive")
		}
		if !s.notifyTestLimiter.Allow() {
			return nil, nil, fmt.Errorf("rate limit exceeded: at most %d notification channel tests per minute", handlers.ChannelTestRatePerMinute)
		}
		sendErr, err := handlers.TestSavedNotificationChannel(ctx, s.db, s.notifyEnv, input.ID)
		switch {
		case errors.Is(err, db.ErrNotFound):
			return nil, nil, fmt.Errorf("notification channel %d not found", input.ID)
		case errors.Is(err, credentials.ErrLocked):
			r, _ := textResult(map[string]any{
				"success":            false,
				"credentials_locked": true,
				"error":              err.Error(),
			})
			return r, nil, nil
		case err != nil:
			return nil, nil, fmt.Errorf("testing notification channel %d: %w", input.ID, err)
		case sendErr != nil:
			r, _ := textResult(map[string]any{
				"success": false,
				"error":   "Test notification failed: " + sendErr.Error(),
			})
			return r, nil, nil
		default:
			r, _ := textResult(map[string]any{
				"success": true,
				"message": "Test notification sent",
			})
			return r, nil, nil
		}
	})
}

// addNotificationTools registers Notification Channel MCP tools. The test tool
// is a write/outbound action and is only registered when not in ReadOnly mode.
func (s *MCPServer) addNotificationTools() {
	s.addListNotificationChannelsTool()
	if !s.config.ReadOnly {
		s.addTestNotificationChannelTool()
	}
}
