package realtime

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// These tests exercise the hub from several goroutines at once, the way
// the WebSocket read goroutines and the hub's Run loop do in production.
// Run them with -race.

func startHub(t *testing.T) *Hub {
	t.Helper()
	h := NewHub()
	go h.Run()
	return h
}

func newTestClient(h *Hub, tenant string, service bool, buf int) *Client {
	return &Client{hub: h, tenantID: tenant, service: service, send: make(chan []byte, buf)}
}

// drain reads c.send until it is closed or stop is closed.
func drain(c *Client, stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	for {
		select {
		case _, ok := <-c.send:
			if !ok {
				return
			}
		case <-stop:
			return
		}
	}
}

func isRemoved(h *Hub, c *Client) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return c.removed
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// Subscribes arriving while an event is being fanned out to the same
// channel must not race with the fan-out loop.
func TestHub_SubscribeDuringBroadcast(t *testing.T) {
	h := startHub(t)
	const tenant, channel = "p1", "db:items"

	stop := make(chan struct{})
	var drains sync.WaitGroup
	for i := 0; i < 50; i++ {
		c := newTestClient(h, tenant, true, 256)
		h.register <- c
		h.Subscribe(c, channel)
		drains.Add(1)
		go drain(c, stop, &drains)
	}

	var work sync.WaitGroup
	work.Add(2)
	go func() {
		defer work.Done()
		for i := 0; i < 5000; i++ {
			// Not service, no end user: gets nothing, so needs no reader.
			c := newTestClient(h, tenant, false, 1)
			h.Subscribe(c, channel)
		}
	}()
	go func() {
		defer work.Done()
		for i := 0; i < 5000; i++ {
			h.Broadcast(tenant, channel, []byte(`{}`), "")
		}
	}()
	work.Wait()
	close(stop)
	drains.Wait()
}

// A slow client is dropped by the fan-out loop and then unregistered again
// by its read goroutine; in between, that goroutine can still send replies
// and subscribe. None of that may panic, and the project's connection
// count must stay right.
func TestHub_DroppedSlowClient(t *testing.T) {
	h := startHub(t)
	const tenant, channel = "p1", "db:items"

	slow := newTestClient(h, tenant, true, 1)
	other := newTestClient(h, tenant, true, 256)
	h.register <- slow
	h.register <- other
	h.Subscribe(slow, channel)

	// Fill slow's buffer; the next event drops it.
	for i := 0; i < 3; i++ {
		h.Broadcast(tenant, channel, []byte(`{"n":1}`), "")
	}
	waitFor(t, "slow client dropped", func() bool { return isRemoved(h, slow) })

	// What its read goroutine may still do before it notices.
	if slow.trySend([]byte(`{"action":"subscribed"}`)) {
		t.Error("trySend on a removed client reported success")
	}
	h.Subscribe(slow, channel)
	h.unregister <- slow // readPump's deferred unregister
	h.unregister <- slow

	// The fan-out loop must not see it again.
	for i := 0; i < 3; i++ {
		h.Broadcast(tenant, channel, []byte(`{"n":2}`), "")
	}
	h.mu.RLock()
	_, back := h.clients[tenant+":"+channel][slow]
	h.mu.RUnlock()
	if back {
		t.Error("a removed client was subscribed again")
	}

	waitFor(t, "connection count", func() bool { return h.ConnectionCount(tenant) == 1 })
	time.Sleep(20 * time.Millisecond)
	if got := h.ConnectionCount(tenant); got != 1 {
		t.Errorf("ConnectionCount = %d, want 1 (other is still connected)", got)
	}

	// The send channel is closed exactly once: draining it ends.
	for range slow.send {
	}
}

// Removing the same client from several goroutines closes its channel
// once and counts it once.
func TestHub_ConcurrentRemove(t *testing.T) {
	h := startHub(t)
	a := newTestClient(h, "p1", true, 4)
	b := newTestClient(h, "p1", true, 4)
	h.register <- a
	h.register <- b
	h.Subscribe(a, "db:x")

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.removeClient(a)
			a.trySend([]byte(`{}`))
		}()
	}
	wg.Wait()
	if got := h.ConnectionCount("p1"); got != 1 {
		t.Errorf("ConnectionCount = %d, want 1", got)
	}
}

// A connection can hold at most MaxSubscriptionsPerClient channels, a
// repeated subscribe doesn't count again, and overlong names are refused.
func TestHub_SubscriptionLimits(t *testing.T) {
	h := startHub(t)
	c := newTestClient(h, "p1", true, 4)
	h.register <- c

	for i := 0; i < MaxSubscriptionsPerClient; i++ {
		if err := h.Subscribe(c, fmt.Sprintf("db:t%d", i)); err != nil {
			t.Fatalf("subscribe %d: %v", i, err)
		}
	}
	if err := h.Subscribe(c, "db:t0"); err != nil {
		t.Errorf("repeated subscribe: %v", err)
	}
	if err := h.Subscribe(c, "db:one-too-many"); !errors.Is(err, ErrTooManySubscriptions) {
		t.Errorf("subscribe over the cap: err = %v, want ErrTooManySubscriptions", err)
	}
	c.mu.Lock()
	n := len(c.subscriptions)
	c.mu.Unlock()
	if n != MaxSubscriptionsPerClient {
		t.Errorf("subscriptions = %d, want %d", n, MaxSubscriptionsPerClient)
	}

	// Unsubscribing frees a slot.
	h.Unsubscribe(c, "db:t1")
	if err := h.Subscribe(c, "db:new"); err != nil {
		t.Errorf("subscribe after unsubscribe: %v", err)
	}

	other := newTestClient(h, "p1", true, 4)
	if err := h.Subscribe(other, "db:"+strings.Repeat("x", MaxChannelLength)); !errors.Is(err, ErrChannelTooLong) {
		t.Errorf("long channel: err = %v, want ErrChannelTooLong", err)
	}
}

// Dropping a slow client also ends its socket, so the connection doesn't
// stay open after it stopped counting toward the project's limit.
func TestHub_DroppedSlowClientSocketClosed(t *testing.T) {
	serverConn := make(chan *websocket.Conn, 1)
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serverConn <- c
	}))
	defer srv.Close()

	peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	conn := <-serverConn

	h := startHub(t)
	const tenant, channel = "p1", "db:items"
	slow := newTestClient(h, tenant, true, 1)
	slow.conn = conn
	h.register <- slow
	h.Subscribe(slow, channel)
	for i := 0; i < 3; i++ {
		h.Broadcast(tenant, channel, []byte(`{"n":1}`), "")
	}
	waitFor(t, "slow client dropped", func() bool { return isRemoved(h, slow) })

	_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := peer.ReadMessage(); err == nil {
		t.Fatal("peer read a message; want the connection closed")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("socket still open after the client was dropped")
	}
}
