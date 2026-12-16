package mcpserver

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/vault/internal/api/handlers"
)

type getRecoveryKitStatusInput struct{}

func (s *MCPServer) addGetRecoveryKitStatusTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name: "get_recovery_kit_status",
		Description: "Get read-only Disaster Recovery Kit export status: last exported_at timestamp (or null when never exported), " +
			"status (never, current, stale, or unknown for legacy exports without a recorded fingerprint), and matches_current_server_key. " +
			"Never returns key material, kit contents, or Destination details.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ getRecoveryKitStatusInput) (*mcp.CallToolResult, any, error) {
		status, err := handlers.ReadRecoveryKitStatus(s.db)
		if err != nil {
			return nil, nil, fmt.Errorf("reading recovery kit status: %w", err)
		}
		r, _ := textResult(status)
		return r, nil, nil
	})
}
