package realtime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestSweepSessions: a token connection whose session has ended is closed;
// one still valid, one whose check fails, and an API-key connection stay
// open; the closed one stops counting toward the project's connections.
func TestSweepSessions(t *testing.T) {
	hub := NewHub()
	go hub.Run()

	var mu sync.Mutex
	verdict := map[string]error{} // token → nil (valid) / errEnded / other error
	errEnded := errors.New("ended")
	srv := httptest.NewServer(HandleWebSocket(hub, func(_ context.Context, token, _ string) (AuthorizedClient, error) {
		ac := AuthorizedClient{ProjectID: "p1", Plan: "pro", Service: true}
		if token == "key" {
			ac.APIKeyHash = "hash"
			return ac, nil
		}
		ac.Recheck = func(context.Context) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			switch err := verdict[token]; {
			case err == nil:
				return true, nil
			case errors.Is(err, errEnded):
				return false, nil
			default:
				return true, err
			}
		}
		return ac, nil
	}, func(*http.Request) bool { return true }, false))
	defer srv.Close()
	wsURL := strings.Replace(srv.URL, "http://", "ws://", 1)

	open := func(token string) *websocket.Conn {
		c, _, err := websocket.DefaultDialer.Dial(wsURL+"?token="+token, nil)
		if err != nil {
			t.Fatalf("dial %s: %v", token, err)
		}
		t.Cleanup(func() { c.Close() })
		_, _, _ = c.ReadMessage() // welcome
		return c
	}
	ended, valid, unknown, key := open("ended"), open("valid"), open("unknown"), open("key")
	waitFor(t, "4 connections", func() bool { return hub.ConnectionCount("p1") == 4 })

	// Every session still valid: nothing closed.
	if n := hub.SweepSessions(context.Background()); n != 0 {
		t.Fatalf("closed %d connections while every session was valid", n)
	}

	mu.Lock()
	verdict["ended"] = errEnded
	verdict["unknown"] = errors.New("db down")
	mu.Unlock()
	if n := hub.SweepSessions(context.Background()); n != 1 {
		t.Fatalf("closed %d connections, want 1", n)
	}

	_ = ended.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := ended.ReadMessage(); err == nil {
		t.Error("the ended session's connection is still open")
	}
	waitFor(t, "3 connections", func() bool { return hub.ConnectionCount("p1") == 3 })

	for name, c := range map[string]*websocket.Conn{"valid": valid, "unknown": unknown, "key": key} {
		if err := c.WriteJSON(map[string]string{"action": "subscribe", "channel": "db:t"}); err != nil {
			t.Fatalf("%s: write: %v", name, err)
		}
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, _, err := c.ReadMessage(); err != nil {
			t.Errorf("%s connection was closed: %v", name, err)
		}
	}

	// The ended session left the map and the API-key client was never in
	// it: only the valid and the unknown token clients remain.
	hub.mu.RLock()
	n := len(hub.sessions)
	hub.mu.RUnlock()
	if n != 2 {
		t.Errorf("sessions tracked = %d, want 2", n)
	}
}
