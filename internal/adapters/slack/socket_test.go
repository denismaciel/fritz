package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"fritz/internal/engine"
	"fritz/internal/ingress"
)

func wsURLFromHTTP(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

func makeMessageEnvelope(t *testing.T, envelopeID, eventID, user, channel, text string) []byte {
	t.Helper()
	eventRaw, err := json.Marshal(Event{
		Type:        "message",
		User:        user,
		Text:        text,
		Channel:     channel,
		ChannelType: "im",
		TS:          "100.1",
	})
	if err != nil {
		t.Fatalf("Marshal(Event) error = %v", err)
	}
	payloadRaw, err := json.Marshal(EventsAPIEnvelope{
		TeamID:  "T1",
		EventID: eventID,
		Event:   eventRaw,
	})
	if err != nil {
		t.Fatalf("Marshal(EventsAPIEnvelope) error = %v", err)
	}
	envRaw, err := json.Marshal(SocketEnvelope{
		EnvelopeID: envelopeID,
		Type:       "events_api",
		Payload:    payloadRaw,
	})
	if err != nil {
		t.Fatalf("Marshal(SocketEnvelope) error = %v", err)
	}
	return envRaw
}

func TestRepro_BUG_17_ContextCancelUnblocksIdleSocket(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	serverDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		defer close(serverDone)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	sock, err := DialSocket(context.Background(), wsURLFromHTTP(server.URL))
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	defer sock.Close()

	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(t.TempDir(), testRuntimeConfig()), &fakeClient{}, &fakeHandler{}, Config{
		AllowedUsers: []string{"U1"},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- adapter.consumeSocket(ctx, sock)
	}()

	time.Sleep(40 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("consumeSocket() error = %v, want nil on ctx cancel", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("consumeSocket hung after context cancellation")
	}
	<-serverDone
}

func TestRepro_BUG_17_HalfOpenTCPReadDeadlineRecovers(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	hold := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// Never read from conn: simulates a half-open TCP connection that drops pings / never sends pongs.
		<-hold
	}))
	defer func() {
		close(hold)
		server.Close()
	}()

	sock, err := DialSocketWithOptions(context.Background(), wsURLFromHTTP(server.URL), SocketOptions{
		PongWait:     120 * time.Millisecond,
		PingInterval: 40 * time.Millisecond,
		WriteTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("DialSocketWithOptions() error = %v", err)
	}
	defer sock.Close()

	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(t.TempDir(), testRuntimeConfig()), &fakeClient{}, &fakeHandler{}, Config{
		AllowedUsers: []string{"U1"},
	})

	done := make(chan error, 1)
	go func() {
		done <- adapter.consumeSocket(context.Background(), sock)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected timeout error on unresponsive half-open socket, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("consumeSocket hung indefinitely on half-open socket without read deadline")
	}
}

func TestSocketKeepaliveStaysAliveWhenServerPongs(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	sendNow := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// Gorilla's ReadMessage automatically answers Ping frames with Pong.
		go func() {
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		<-sendNow
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"hello"}`))
		<-time.After(100 * time.Millisecond)
	}))
	defer server.Close()

	sock, err := DialSocketWithOptions(context.Background(), wsURLFromHTTP(server.URL), SocketOptions{
		PongWait:     120 * time.Millisecond,
		PingInterval: 35 * time.Millisecond,
		WriteTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("DialSocketWithOptions() error = %v", err)
	}
	defer sock.Close()

	// Start reading immediately (as consumeSocket does) and wait longer than 2x PongWait
	// before sending a frame; ping/pong must keep the connection alive across the idle window.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	type readRes struct {
		env SocketEnvelope
		err error
	}
	resCh := make(chan readRes, 1)
	go func() {
		env, readErr := sock.ReadEnvelopeContext(ctx)
		resCh <- readRes{env: env, err: readErr}
	}()

	time.Sleep(260 * time.Millisecond)
	close(sendNow)

	res := <-resCh
	if res.err != nil {
		t.Fatalf("ReadEnvelopeContext() error = %v (keepalive should have refreshed read deadline)", res.err)
	}
	if res.env.Type != "hello" {
		t.Fatalf("env.Type = %q, want hello", res.env.Type)
	}
}

func TestRepro_BUG_17_DisconnectTriggersReconnect(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var connCount atomic.Int32
	secondHandled := make(chan struct{}, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		num := connCount.Add(1)
		if num == 1 {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"disconnect","reason":"refresh_requested"}`))
			return
		}
		// Second connection delivers a real event and reads ack.
		_ = conn.WriteMessage(websocket.TextMessage, makeMessageEnvelope(t, "env-2", "E_RECONNECT", "U1", "D1", "after reconnect"))
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := &fakeClient{
		openSocketFn: func(callCtx context.Context) (*SocketConn, error) {
			return DialSocketWithOptions(callCtx, wsURLFromHTTP(server.URL), SocketOptions{
				PongWait:     time.Second,
				PingInterval: 300 * time.Millisecond,
			})
		},
	}
	handler := &fakeHandler{
		result: ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "ok"}}},
		streamFn: func(_ context.Context, msg ingress.InboundMessage, _ func(engine.Event) error) (ingress.HandleResult, error) {
			select {
			case secondHandled <- struct{}{}:
			default:
			}
			return ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "ok"}}}, nil
		},
	}
	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(t.TempDir(), testRuntimeConfig()), client, handler, Config{
		AllowedUsers: []string{"U1"},
	})
	adapter.reconnectBase = 10 * time.Millisecond
	adapter.reconnectMax = 50 * time.Millisecond

	runDone := make(chan error, 1)
	go func() {
		runDone <- adapter.Run(ctx)
	}()

	select {
	case <-secondHandled:
	case <-time.After(3 * time.Second):
		t.Fatalf("adapter did not reconnect and handle event after disconnect (connCount=%d)", connCount.Load())
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Run() did not exit cleanly on cancel")
	}
	if connCount.Load() < 2 {
		t.Fatalf("connCount = %d, want >= 2", connCount.Load())
	}
}

func TestRepro_BUG_17_NonBlockingAckDuringLongTurn(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	acks := make(chan string, 4)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		go func() {
			for {
				_, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var ack struct {
					EnvelopeID string `json:"envelope_id"`
				}
				if json.Unmarshal(data, &ack) == nil && ack.EnvelopeID != "" {
					acks <- ack.EnvelopeID
				}
			}
		}()

		_ = conn.WriteMessage(websocket.TextMessage, makeMessageEnvelope(t, "env-slow-1", "E_SLOW_1", "U1", "D1", "first"))
		_ = conn.WriteMessage(websocket.TextMessage, makeMessageEnvelope(t, "env-slow-2", "E_SLOW_2", "U1", "D1", "second"))
		<-r.Context().Done()
	}))
	defer server.Close()

	sock, err := DialSocket(context.Background(), wsURLFromHTTP(server.URL))
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	defer sock.Close()

	gate := make(chan struct{})
	client := &fakeClient{}
	handler := &fakeHandler{
		streamFn: func(ctx context.Context, _ ingress.InboundMessage, _ func(engine.Event) error) (ingress.HandleResult, error) {
			select {
			case <-gate:
				return ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "done"}}}, nil
			case <-ctx.Done():
				return ingress.HandleResult{}, ctx.Err()
			}
		},
	}
	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(t.TempDir(), testRuntimeConfig()), client, handler, Config{
		AllowedUsers: []string{"U1"},
	})

	ctx, cancel := context.WithCancel(context.Background())
	consumeDone := make(chan error, 1)
	go func() {
		consumeDone <- adapter.consumeSocket(ctx, sock)
	}()

	// Both envelopes MUST be acknowledged promptly even though the handler is blocked on gate!
	gotAcks := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case id := <-acks:
			gotAcks[id] = true
		case <-time.After(time.Second):
			t.Fatalf("envelope ack blocked behind slow turn; received acks = %#v", gotAcks)
		}
	}
	if !gotAcks["env-slow-1"] || !gotAcks["env-slow-2"] {
		t.Fatalf("unexpected acks: %#v", gotAcks)
	}

	// Unblock turns, wait for workers, then shut down socket.
	close(gate)
	deadline := time.Now().Add(2 * time.Second)
	for len(client.snapshotPosts()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(client.snapshotPosts()) != 2 {
		t.Fatalf("expected 2 posts after unblocking turns, got %d", len(client.snapshotPosts()))
	}

	cancel()
	<-consumeDone
	adapter.waitWorkers()
}

func TestRepro_BUG_17_InvalidEnvelopesNotAcked(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var ackMu sync.Mutex
	var acked []string
	validAcked := make(chan struct{}, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		go func() {
			for {
				_, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var ack struct {
					EnvelopeID string `json:"envelope_id"`
				}
				if json.Unmarshal(data, &ack) == nil && ack.EnvelopeID != "" {
					ackMu.Lock()
					acked = append(acked, ack.EnvelopeID)
					ackMu.Unlock()
					if ack.EnvelopeID == "env-valid" {
						select {
						case validAcked <- struct{}{}:
						default:
						}
					}
				}
			}
		}()

		// 1. Malformed outer JSON.
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{not valid json`))
		// 2. Invalid events_api payload (not an EventsAPIEnvelope object).
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"envelope_id":"env-bad-payload","type":"events_api","payload":"not-an-object"}`))
		// 3. Valid outer payload, missing event.type.
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"envelope_id":"env-bad-event","type":"events_api","payload":{"team_id":"T1","event_id":"E_BAD","event":{}}}`))
		// 4. Unknown envelope type.
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"envelope_id":"env-unknown","type":"unknown_type","payload":{}}`))
		// 5. Valid events_api envelope.
		_ = conn.WriteMessage(websocket.TextMessage, makeMessageEnvelope(t, "env-valid", "E_VALID", "U1", "D1", "good"))

		<-r.Context().Done()
	}))
	defer server.Close()

	sock, err := DialSocket(context.Background(), wsURLFromHTTP(server.URL))
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	defer sock.Close()

	client := &fakeClient{}
	handler := &fakeHandler{result: ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "ok"}}}}
	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(t.TempDir(), testRuntimeConfig()), client, handler, Config{
		AllowedUsers: []string{"U1"},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- adapter.consumeSocket(ctx, sock)
	}()

	select {
	case <-validAcked:
	case <-time.After(2 * time.Second):
		t.Fatalf("valid envelope was not acknowledged")
	}

	cancel()
	<-done
	adapter.waitWorkers()

	ackMu.Lock()
	defer ackMu.Unlock()
	if len(acked) != 1 || acked[0] != "env-valid" {
		t.Fatalf("acked = %#v, want only [env-valid]", acked)
	}
	if len(handler.snapshotStreamCalls()) != 1 {
		t.Fatalf("streamCalls = %d, want 1", len(handler.snapshotStreamCalls()))
	}
}

func TestSocketDeduplicatesInFlightAndConcurrentEventsRaceSafe(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	const uniqueEvents = 12
	totalEnvelopes := uniqueEvents + 2 // +2 duplicates of E_00

	var ackCount atomic.Int32
	allAcked := make(chan struct{}, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		go func() {
			for {
				_, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var ack struct {
					EnvelopeID string `json:"envelope_id"`
				}
				if json.Unmarshal(data, &ack) == nil && ack.EnvelopeID != "" {
					if int(ackCount.Add(1)) == totalEnvelopes {
						select {
						case allAcked <- struct{}{}:
						default:
						}
					}
				}
			}
		}()

		// Send duplicates of E_00 back-to-back while in flight, plus unique events.
		_ = conn.WriteMessage(websocket.TextMessage, makeMessageEnvelope(t, "env-dup-a", "E_00", "U1", "D1", "msg 0"))
		_ = conn.WriteMessage(websocket.TextMessage, makeMessageEnvelope(t, "env-dup-b", "E_00", "U1", "D1", "msg 0"))
		_ = conn.WriteMessage(websocket.TextMessage, makeMessageEnvelope(t, "env-dup-c", "E_00", "U1", "D1", "msg 0"))
		for i := 1; i < uniqueEvents; i++ {
			_ = conn.WriteMessage(websocket.TextMessage, makeMessageEnvelope(
				t,
				fmt.Sprintf("env-%02d", i),
				fmt.Sprintf("E_%02d", i),
				"U1",
				"D1",
				fmt.Sprintf("msg %d", i),
			))
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	sock, err := DialSocket(context.Background(), wsURLFromHTTP(server.URL))
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	defer sock.Close()

	client := &fakeClient{}
	handler := &fakeHandler{
		streamFn: func(_ context.Context, _ ingress.InboundMessage, _ func(engine.Event) error) (ingress.HandleResult, error) {
			time.Sleep(15 * time.Millisecond)
			return ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "ok"}}}, nil
		},
	}
	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(t.TempDir(), testRuntimeConfig()), client, handler, Config{
		AllowedUsers: []string{"U1"},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- adapter.consumeSocket(ctx, sock)
	}()

	select {
	case <-allAcked:
	case <-time.After(3 * time.Second):
		t.Fatalf("only %d/%d envelopes acked", ackCount.Load(), totalEnvelopes)
	}

	// Wait for all workers to finish before canceling so every event records itself as seen.
	deadline := time.Now().Add(3 * time.Second)
	for len(client.snapshotPosts()) < uniqueEvents && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	<-done
	adapter.waitWorkers()

	if calls := len(handler.snapshotStreamCalls()); calls != uniqueEvents {
		t.Fatalf("streamCalls = %d, want %d (duplicates should be deduplicated)", calls, uniqueEvents)
	}
	for i := 0; i < uniqueEvents; i++ {
		id := fmt.Sprintf("E_%02d", i)
		if !adapter.isSeenEvent(id) {
			t.Errorf("expected event %s to be persisted in events.json", id)
		}
	}
}

func TestNilSocketConnErrorsSafely(t *testing.T) {
	var s *SocketConn
	if _, err := s.ReadEnvelope(); err == nil {
		t.Fatalf("expected error from nil ReadEnvelope")
	}
	if err := s.Ack("e1"); err == nil {
		t.Fatalf("expected error from nil Ack")
	}
	if err := s.Ping(); err == nil {
		t.Fatalf("expected error from nil Ping")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close() on nil SocketConn error = %v", err)
	}
	if !errors.Is(errSocketDisconnect, errSocketDisconnect) {
		t.Fatalf("errSocketDisconnect sentinel mismatch")
	}
}
