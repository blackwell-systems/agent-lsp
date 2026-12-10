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
// This runs on every session initialization and every start_lsp. Wiring a
// client again replaces its subscriptions (see Hub.Rewire), and clients no
// longer in use are unwired by unwireReplacedClients.
func wireNotificationsToClient(hub *notify.Hub, client *lsp.LSPClient) {
	if client == nil {
		return
	}
	stale := notify.NewStaleNotifier(hub, 3*time.Second)
	stops := []func(){
		// Diagnostic notifications (debounced).
		notify.SubscribeDiagnostics(hub, client),
		// Diagnostic regression detection (fires when new errors appear).
		notify.SubscribeDiagnosticChanges(hub, client),
		// Workspace ready notification (polls until indexed).
		notify.SubscribeWorkspaceReady(hub, client, 2*time.Second),
		// Health monitoring (polls for process liveness).
		notify.SubscribeHealth(hub, client, 5*time.Second),
		// Stale reference detection (debounces file changes).
		stale.Stop,
	}
	// Bridge file watcher events to the stale notifier.
	stops = append(stops, client.SubscribeToFileChanges(func(changes []types.FileChangeEvent) {
		fileChanges := make([]notify.FileChange, len(changes))
		for i, c := range changes {
			fileChanges[i] = notify.FileChange{
				URI:        c.URI,
				ChangeType: c.Type,
			}
		}
		stale.OnFileChange(fileChanges)
	}))
	hub.Rewire(client, stops)
}

// unwireReplacedClients stops the notification channels of clients that are
// no longer in use after start_lsp or restart_lsp_server replaced them.
func unwireReplacedClients(hub *notify.Hub, current []*lsp.LSPClient) {
	if hub == nil {
		return
	}
	keep := make(map[any]bool, len(current))
	for _, c := range current {
		if c != nil {
			keep[c] = true
		}
	}
	hub.UnwireExcept(keep)
}

// wireNotifications wires client (the one start_lsp just made current) and
// unwires the clients it replaced.
func (d toolDeps) wireNotifications(client *lsp.LSPClient) {
	if d.notifyHub == nil {
		return
	}
	wireNotificationsToClient(d.notifyHub, client)
	unwireReplacedClients(d.notifyHub, workspaceQueryClients(d.cs, d.resolver))
}
