// notifications.go wires the proactive notification Hub into the MCP server
// lifecycle. It provides the concrete NotificationSender implementation and
// helper functions to connect notification channels to an LSPClient.
package main

import (
	"context"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/notify"
	"github.com/blackwell-systems/agent-lsp/internal/types"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpNotifySender implements notify.NotificationSender for every connected
// MCP session.
type mcpNotifySender struct {
	server *mcp.Server
}

// SendLog emits a logging/message notification to every session that asked
// for logs at this level.
func (s *mcpNotifySender) SendLog(level, logger, message string) error {
	return broadcastLog(s.server, level, logger, message)
}

// SendResourceUpdated emits a resources/updated notification to subscribed clients.
func (s *mcpNotifySender) SendResourceUpdated(uri string) error {
	return s.server.ResourceUpdated(context.Background(), &mcp.ResourceUpdatedNotificationParams{
		URI: uri,
	})
}

// setupNotificationHub creates a Hub with no sender (sender is set later when
// the MCP client session initializes).
func setupNotificationHub() *notify.Hub {
	return notify.NewHub(nil)
}

// wireNotificationsToClient subscribes the notification hub to all channels
// provided by the given LSP client: diagnostics, workspace readiness, health
// monitoring, and file change staleness detection.
//
// Each client is wired once. This runs on every session initialization and
// every start_lsp, and wiring a client again would subscribe it again, so
// every diagnostic and health notification would be sent once per wiring.
func wireNotificationsToClient(hub *notify.Hub, client *lsp.LSPClient) {
	if client == nil || !hub.MarkWired(client) {
		return
	}
	// Diagnostic notifications (debounced).
	stopDiag := notify.SubscribeDiagnostics(hub, client)
	hub.AddStopFunc(stopDiag)

	// Diagnostic regression detection (fires when new errors appear).
	stopDiagChange := notify.SubscribeDiagnosticChanges(hub, client)
	hub.AddStopFunc(stopDiagChange)

	// Workspace ready notification (polls until indexed).
	stopReady := notify.SubscribeWorkspaceReady(hub, client, 2*time.Second)
	hub.AddStopFunc(stopReady)

	// Health monitoring (polls for process liveness).
	stopHealth := notify.SubscribeHealth(hub, client, 5*time.Second)
	hub.AddStopFunc(stopHealth)

	// Stale reference detection (debounces file changes).
	stale := notify.NewStaleNotifier(hub, 3*time.Second)
	hub.AddStopFunc(stale.Stop)

	// Bridge file watcher events to the stale notifier.
	client.SubscribeToFileChanges(func(changes []types.FileChangeEvent) {
		fileChanges := make([]notify.FileChange, len(changes))
		for i, c := range changes {
			fileChanges[i] = notify.FileChange{
				URI:        c.URI,
				ChangeType: c.Type,
			}
		}
		stale.OnFileChange(fileChanges)
	})
}
