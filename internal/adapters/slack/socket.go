package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	defaultSocketDialTimeout  = 15 * time.Second
	defaultSocketPongWait     = 60 * time.Second
	defaultSocketPingInterval = 20 * time.Second
	defaultSocketWriteTimeout = 10 * time.Second
	maxSocketEnvelopeBytes    = 4 * 1024 * 1024 // 4 MiB
)

var errMalformedEnvelope = errors.New("slack malformed socket envelope")

// SocketOptions configures Socket Mode connection timeouts and keepalive behavior.
type SocketOptions struct {
	DialTimeout  time.Duration
	PongWait     time.Duration
	PingInterval time.Duration
	WriteTimeout time.Duration
	ReadLimit    int64
}

type SocketConn struct {
	conn         *websocket.Conn
	mu           sync.Mutex
	closeOnce    sync.Once
	done         chan struct{}
	pongWait     time.Duration
	pingInterval time.Duration
	writeTimeout time.Duration
}

func DialSocket(ctx context.Context, url string) (*SocketConn, error) {
	return DialSocketWithOptions(ctx, url, SocketOptions{})
}

func DialSocketWithOptions(ctx context.Context, url string, opts SocketOptions) (*SocketConn, error) {
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultSocketDialTimeout
	}
	dialer := websocket.Dialer{
		HandshakeTimeout: dialTimeout,
	}
	conn, _, err := dialer.DialContext(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	return newSocketConn(conn, opts), nil
}

func newSocketConn(conn *websocket.Conn, opts SocketOptions) *SocketConn {
	pongWait := opts.PongWait
	if pongWait <= 0 {
		pongWait = defaultSocketPongWait
	}
	pingInterval := opts.PingInterval
	if pingInterval <= 0 {
		pingInterval = defaultSocketPingInterval
	}
	if pingInterval >= pongWait {
		pingInterval = max(pongWait/3, time.Millisecond)
	}
	writeTimeout := opts.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = defaultSocketWriteTimeout
	}
	readLimit := opts.ReadLimit
	if readLimit <= 0 {
		readLimit = maxSocketEnvelopeBytes
	}

	conn.SetReadLimit(readLimit)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})
	defaultPing := conn.PingHandler()
	conn.SetPingHandler(func(appData string) error {
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))
		return defaultPing(appData)
	})

	s := &SocketConn{
		conn:         conn,
		done:         make(chan struct{}),
		pongWait:     pongWait,
		pingInterval: pingInterval,
		writeTimeout: writeTimeout,
	}
	go s.keepalive()
	return s
}

func (s *SocketConn) keepalive() {
	ticker := time.NewTicker(s.pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			if err := s.Ping(); err != nil {
				_ = s.Close()
				return
			}
		}
	}
}

func (s *SocketConn) Ping() error {
	if s == nil || s.conn == nil {
		return fmt.Errorf("socket not connected")
	}
	return s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(s.writeTimeout))
}

func (s *SocketConn) ReadEnvelope() (SocketEnvelope, error) {
	return s.ReadEnvelopeContext(context.Background())
}

func (s *SocketConn) ReadEnvelopeContext(ctx context.Context) (SocketEnvelope, error) {
	if s == nil || s.conn == nil {
		return SocketEnvelope{}, fmt.Errorf("socket not connected")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		_ = s.Close()
		return SocketEnvelope{}, err
	}
	stop := context.AfterFunc(ctx, func() {
		_ = s.Close()
	})
	defer stop()

	if s.pongWait > 0 {
		_ = s.conn.SetReadDeadline(time.Now().Add(s.pongWait))
	}
	_, data, err := s.conn.ReadMessage()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return SocketEnvelope{}, ctxErr
		}
		return SocketEnvelope{}, err
	}
	if s.pongWait > 0 {
		_ = s.conn.SetReadDeadline(time.Now().Add(s.pongWait))
	}
	var envelope SocketEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return SocketEnvelope{}, fmt.Errorf("%w: %v", errMalformedEnvelope, err)
	}
	return envelope, nil
}

func (s *SocketConn) Ack(envelopeID string) error {
	if s == nil || s.conn == nil {
		return fmt.Errorf("socket not connected")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.conn.SetWriteDeadline(time.Now().Add(s.writeTimeout)); err != nil {
		return err
	}
	return s.conn.WriteJSON(map[string]string{"envelope_id": envelopeID})
}

func (s *SocketConn) Close() error {
	if s == nil || s.conn == nil {
		return nil
	}
	var closeErr error
	s.closeOnce.Do(func() {
		if s.done != nil {
			close(s.done)
		}
		closeErr = s.conn.Close()
	})
	return closeErr
}
