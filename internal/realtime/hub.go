// Package realtime provides a WebSocket engine that pushes database change
// events to connected clients. Cross-instance fan-out uses Redis pub/sub;
// when Redis is unavailable, events are delivered only to clients connected
// to the local gateway instance (graceful degradation).
package realtime

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Client represents a single WebSocket connection.
//
// endUserID + service let the hub decide per-event whether a given
// client is entitled to receive a row (fail closed; see shouldReceive).
// The two fields are populated by HandleWebSocket from the Authorize
// callback:
//   - service=true → eb_sk_* apikey or platform JWT. The client sees
//     every row; matches the "service role" semantics RLS already uses
//     on the REST side.
//   - endUserID != "" → end-user JWT. The client sees only rows whose
//     ownership column (user_id/owner_id/created_by/uploaded_by) equals
//     this value.
//   - both empty → eb_pk_* apikey, no signed-in user. The client sees
//     nothing from owner-scoped or owner-less tables; an anon subscriber
//     can never be proven to be allowed a row, so nothing is delivered.
type Client struct {
	hub           *Hub
	conn          *websocket.Conn
	tenantID      string
	endUserID     string
	service       bool
	denied        map[string]bool                         // tables whose db: channels are refused
	apiKeyHash    string                                  // SHA-256 of the API key it connected with ("" for JWTs)
	recheck       func(ctx context.Context) (bool, error) // re-validates a JWT session (nil for API keys)
	subscriptions []string                                // channels like "db:users", "db:users:uuid", "storage:bucket"
	send          chan []byte
	mu            sync.Mutex // protects subscriptions

	// sendMu guards sendClosed and every send on or close of send, so a
	// send never meets a closed channel and the channel is closed once.
	sendMu     sync.Mutex
	sendClosed bool

	// removed is set (under Hub.mu) the first time the hub removes the
	// client; later removals and subscribes are no-ops.
	removed bool
}

// trySend queues b for the client without blocking. It reports false
// when the buffer is full or the client has been removed.
func (c *Client) trySend(b []byte) bool {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.sendClosed {
		return false
	}
	select {
	case c.send <- b:
		return true
	default:
		return false
	}
}

// closeSend closes the send channel once (writePump then exits).
func (c *Client) closeSend() {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if !c.sendClosed {
		c.sendClosed = true
		close(c.send)
	}
}

// shouldReceive reports whether this client is entitled to a row whose
// detected owner column equals ownerUserID. ownerUserID is "" when the
// row has no recognised owner column (user_id / owner_id / created_by /
// uploaded_by) — see ownerUserIDFromRow.
//
// Fail closed: realtime must never deliver a row the subscriber could
// not read via REST under RLS. We can only prove that for the service
// role (RLS bypass) and for an end-user who is the row's recognised
// owner. Everything else — an owner-less row whose visibility we can't
// establish (a table scoped by tenant_id / org_id / a custom column, a
// service-only table, a genuinely public one), an anonymous subscriber,
// or a row owned by someone else — is withheld.
//
// This is deliberately stricter than REST for genuinely public tables
// without an owner column (those end-users/anon stop receiving events):
// without resolving the table's policy we cannot tell a public table
// apart from a privately-scoped one, so we withhold rather than leak.
// Restoring public-table delivery is the policy-aware follow-up.
func (c *Client) shouldReceive(ownerUserID string) bool {
	if c.service {
		return true
	}
	return ownerUserID != "" && c.endUserID != "" && c.endUserID == ownerUserID
}

// Event represents a database change event broadcast to clients.
type Event struct {
	Channel   string                 `json:"channel"`              // e.g. "db:users"
	Type      string                 `json:"type"`                 // INSERT, UPDATE, DELETE
	Record    map[string]interface{} `json:"record"`               // new/current row
	OldRecord map[string]interface{} `json:"old_record,omitempty"` // previous row (UPDATE/DELETE)
	Timestamp time.Time              `json:"timestamp"`
}

// Hub manages WebSocket connections per tenant and broadcasts events to
// matching subscribers. It is goroutine-safe.
type Hub struct {
	// clients maps "tenant:channel" keys to the set of subscribed clients.
	clients map[string]map[*Client]bool

	// tenantConns tracks per-tenant connection counts for limit enforcement.
	tenantConns map[string]int

	// keyed holds the clients that connected with an API key, so a key
	// that was rotated or regenerated away can be found (SweepRevokedKeys).
	keyed map[*Client]struct{}

	// sessions holds the clients that connected with a token whose access
	// must be re-checked while the connection is open (SweepSessions).
	sessions map[*Client]struct{}

	register   chan *Client
	unregister chan *Client
	broadcast  chan *broadcastMsg

	mu sync.RWMutex
}

// broadcastMsg carries an event together with the target key so the Run loop
// can route it to the correct set of clients.
type broadcastMsg struct {
	key         string // "tenantID:channel"
	event       []byte // JSON-encoded Event
	ownerUserID string // "" if the row has no owner column; otherwise the value of user_id/owner_id/created_by/uploaded_by
}

// NewHub creates a Hub ready to be started with Run().
func NewHub() *Hub {
	return &Hub{
		clients:     make(map[string]map[*Client]bool),
		tenantConns: make(map[string]int),
		keyed:       make(map[*Client]struct{}),
		sessions:    make(map[*Client]struct{}),
		register:    make(chan *Client),
		unregister:  make(chan *Client),
		broadcast:   make(chan *broadcastMsg, 256),
	}
}

// Run processes register, unregister, and broadcast messages. It should be
// started in its own goroutine.
func (h *Hub) Run() {
	for {
		select {
		case client := <-h.register:
			h.mu.Lock()
			h.tenantConns[client.tenantID]++
			n := h.tenantConns[client.tenantID]
			if client.apiKeyHash != "" {
				h.keyed[client] = struct{}{}
			}
			if client.recheck != nil {
				h.sessions[client] = struct{}{}
			}
			h.mu.Unlock()
			slog.Debug("client registered",
				"tenant_id", client.tenantID,
				"connections", n,
			)

		case client := <-h.unregister:
			h.removeClient(client)

		case msg := <-h.broadcast:
			// Copy the subscriber set under the lock: Subscribe and
			// Unsubscribe change it from the clients' read goroutines.
			h.mu.RLock()
			clients := make([]*Client, 0, len(h.clients[msg.key]))
			for c := range h.clients[msg.key] {
				clients = append(clients, c)
			}
			h.mu.RUnlock()

			for _, client := range clients {
				if !client.shouldReceive(msg.ownerUserID) {
					// Not provably visible to this client (not the
					// owner, anon, or an owner-less row we can't
					// attribute). Silent skip — equivalent to a
					// SELECT that returned no rows under RLS.
					continue
				}
				// Send buffer full (or the client was removed meanwhile).
				// A full buffer drops the client and ends its socket, so
				// it doesn't stay open uncounted until the write times out.
				if !client.trySend(msg.event) && h.removeClient(client) {
					slog.Warn("dropping slow client",
						"tenant_id", client.tenantID,
						"key", msg.key,
					)
					if client.conn != nil {
						_ = client.conn.Close()
					}
				}
			}
		}
	}
}

const (
	// MaxSubscriptionsPerClient caps the channels one connection can be
	// subscribed to at a time.
	MaxSubscriptionsPerClient = 256
	// MaxChannelLength caps a channel name in bytes.
	MaxChannelLength = 256
)

var (
	// ErrTooManySubscriptions: the connection is at MaxSubscriptionsPerClient.
	ErrTooManySubscriptions = errors.New("too many subscriptions on this connection")
	// ErrChannelTooLong: the channel name is longer than MaxChannelLength.
	ErrChannelTooLong = errors.New("channel name too long")
)

// Subscribe adds a client to the given channel. Subscribing again to a
// channel the client already has is a no-op.
func (h *Hub) Subscribe(client *Client, channel string) error {
	if len(channel) > MaxChannelLength {
		return ErrChannelTooLong
	}
	key := client.tenantID + ":" + channel

	h.mu.Lock()
	defer h.mu.Unlock()

	// A removed client's read goroutine can still deliver a subscribe
	// frame; adding it back would hand the broadcast loop a closed client.
	if client.removed {
		return nil
	}
	if h.clients[key][client] {
		return nil
	}

	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.subscriptions) >= MaxSubscriptionsPerClient {
		return ErrTooManySubscriptions
	}
	if h.clients[key] == nil {
		h.clients[key] = make(map[*Client]bool)
	}
	h.clients[key][client] = true
	client.subscriptions = append(client.subscriptions, channel)

	slog.Debug("client subscribed", "tenant_id", client.tenantID, "channel", channel)
	return nil
}

// Unsubscribe removes a client from the given channel.
func (h *Hub) Unsubscribe(client *Client, channel string) {
	key := client.tenantID + ":" + channel

	h.mu.Lock()
	defer h.mu.Unlock()

	if clients, ok := h.clients[key]; ok {
		delete(clients, client)
		if len(clients) == 0 {
			delete(h.clients, key)
		}
	}

	client.mu.Lock()
	for i, ch := range client.subscriptions {
		if ch == channel {
			client.subscriptions = append(client.subscriptions[:i], client.subscriptions[i+1:]...)
			break
		}
	}
	client.mu.Unlock()

	slog.Debug("client unsubscribed", "tenant_id", client.tenantID, "channel", channel)
}

// Broadcast sends a JSON-encoded event to clients subscribed to the
// key. ownerUserID, when non-empty, is the row's owner column value
// (user_id / owner_id / created_by / uploaded_by) — delivery is filtered
// to that user (and the service role). "" means the row has no
// recognised owner column: it is delivered only to service clients, not
// to end-users or anon (fail closed — see shouldReceive).
func (h *Hub) Broadcast(tenantID, channel string, data []byte, ownerUserID string) {
	h.broadcast <- &broadcastMsg{
		key:         tenantID + ":" + channel,
		event:       data,
		ownerUserID: ownerUserID,
	}
}

// ConnectionCount returns the number of active connections for a tenant.
func (h *Hub) ConnectionCount(tenantID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.tenantConns[tenantID]
}

// removeClient unsubscribes the client from all channels and closes its
// send channel. Safe to call multiple times: only the first call does
// anything (a dropped slow client is removed again when its read goroutine
// unregisters it).
// removeClient removes a client once; it reports whether this call did.
func (h *Hub) removeClient(client *Client) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	if client.removed {
		return false
	}
	client.removed = true

	client.mu.Lock()
	subs := make([]string, len(client.subscriptions))
	copy(subs, client.subscriptions)
	client.subscriptions = nil
	client.mu.Unlock()

	for _, channel := range subs {
		key := client.tenantID + ":" + channel
		if clients, ok := h.clients[key]; ok {
			delete(clients, client)
			if len(clients) == 0 {
				delete(h.clients, key)
			}
		}
	}

	delete(h.keyed, client)
	delete(h.sessions, client)
	h.tenantConns[client.tenantID]--
	if h.tenantConns[client.tenantID] <= 0 {
		delete(h.tenantConns, client.tenantID)
	}

	// Close send channel (writePump will exit).
	client.closeSend()

	slog.Debug("client unregistered", "tenant_id", client.tenantID)
	return true
}
