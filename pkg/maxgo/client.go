package maxgo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"
)

// Connection parameters of the MAX web client.
const (
	origin     = "https://web.max.ru"
	appVersion = "26.7.15"
	userAgent  = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36"
)

// It's only changed by tests.
var wsURL = "wss://api.oneme.ru/websocket"

const (
	requestTimeout = 30 * time.Second
	pingInterval   = 30 * time.Second
	eventBuffer    = 4096
)

// ErrDisconnected is returned for requests that were pending when the connection was lost.
var ErrDisconnected = errors.New("disconnected from MAX")

// ServerError is an error response from MAX.
type ServerError struct {
	Code    string
	Message string
}

func (e *ServerError) Error() string {
	if e.Message == "" {
		return "MAX: " + e.Code
	}
	return "MAX: " + e.Message
}

// IsBadToken reports whether the error means that the login token isn't valid anymore.
func IsBadToken(err error) bool {
	var se *ServerError
	if !errors.As(err, &se) {
		return false
	}
	for _, mark := range []string{"FAIL_LOGIN_TOKEN", "FAIL_LOGOUT_ALL", "auth.token-invalid", "login.token"} {
		if strings.Contains(se.Code, mark) || strings.Contains(se.Message, mark) {
			return true
		}
	}
	return false
}

// Options are the parameters of a connection.
type Options struct {
	// DeviceID is the UUID the login token belongs to. It must stay the same for a login.
	DeviceID string
	// OnEvent is called for every server push, one at a time and in order. It may make requests.
	OnEvent func(*Packet)
	Log     zerolog.Logger
}

// Client is a single connection to MAX. It doesn't reconnect: create a new one after Done is closed.
type Client struct {
	log     zerolog.Logger
	conn    *websocket.Conn
	onEvent func(*Packet)
	events  chan *Packet
	lastCID atomic.Int64

	ctx    context.Context
	cancel context.CancelFunc

	lock    sync.Mutex
	seq     uint16
	pending map[uint16]chan *Packet
	ready   map[int64]chan struct{}
}

// Dial connects to MAX and introduces the client. Closing ctx afterwards doesn't affect the connection.
func Dial(ctx context.Context, opts Options) (*Client, error) {
	ctx, cancelDial := context.WithTimeout(ctx, requestTimeout)
	defer cancelDial()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"User-Agent":      {userAgent},
			"Origin":          {origin},
			"Accept-Language": {"ru-RU,ru;q=0.9,en-US;q=0.8,en;q=0.7"},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to MAX: %w", err)
	}
	conn.SetReadLimit(headerSize + maxPayloadSize)
	c := &Client{
		log:     opts.Log,
		conn:    conn,
		onEvent: opts.OnEvent,
		events:  make(chan *Packet, eventBuffer),
		pending: make(map[uint16]chan *Packet),
		ready:   make(map[int64]chan struct{}),
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	go c.readLoop()
	go c.eventLoop()

	_, err = c.request(ctx, opInit, map[string]any{
		"deviceId": opts.DeviceID,
		"userAgent": map[string]any{
			"deviceType":      "WEB",
			"pushDeviceType":  "WEBPUSH",
			"locale":          "ru",
			"deviceLocale":    "ru",
			"osVersion":       "Mac OS 10.15.7",
			"deviceName":      "Macintosh",
			"headerUserAgent": userAgent,
			"isPWA":           false,
			"appVersion":      appVersion,
			"screen":          "1920x1080",
			"timezone":        "Europe/Moscow",
		},
	})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("handshake failed: %w", err)
	}
	go c.pingLoop()
	return c, nil
}

// Close drops the connection.
func (c *Client) Close() {
	c.cancel()
	_ = c.conn.CloseNow()
}

// Done is closed when the connection is lost.
func (c *Client) Done() <-chan struct{} {
	return c.ctx.Done()
}

// request sends a packet and returns the payload of the response.
func (c *Client) request(ctx context.Context, opcode int16, payload any) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	ch := make(chan *Packet, 1)
	c.lock.Lock()
	c.seq++
	seq := c.seq
	c.pending[seq] = ch
	c.lock.Unlock()
	defer func() {
		c.lock.Lock()
		if c.pending[seq] == ch {
			delete(c.pending, seq)
		}
		c.lock.Unlock()
	}()

	data, err := EncodePacket(CmdRequest, seq, opcode, payload)
	if err != nil {
		return nil, err
	}
	// The connection's context is used because a cancelled write breaks the whole WebSocket.
	writeCtx, cancelWrite := context.WithTimeout(c.ctx, requestTimeout)
	defer cancelWrite()
	if err = c.conn.Write(writeCtx, websocket.MessageBinary, data); err != nil {
		c.Close()
		return nil, fmt.Errorf("%w: %w", ErrDisconnected, err)
	}
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("no response to request %d: %w", opcode, ctx.Err())
	case <-c.ctx.Done():
		return nil, ErrDisconnected
	case pkt := <-ch:
		body := toMap(pkt.Payload)
		if pkt.Cmd == CmdError {
			return nil, &ServerError{
				Code:    toStr(body["error"]),
				Message: firstStr(body, "localizedMessage", "message", "title"),
			}
		}
		return body, nil
	}
}

func (c *Client) readLoop() {
	defer c.Close()
	for {
		_, data, err := c.conn.Read(c.ctx)
		if err != nil {
			if c.ctx.Err() == nil {
				c.log.Debug().Err(err).Msg("Connection to MAX was closed")
			}
			return
		}
		pkt, err := DecodePacket(data)
		if err != nil {
			c.log.Warn().Err(err).Msg("Failed to decode packet")
			if pkt == nil || pkt.Cmd == CmdRequest {
				continue
			}
			// Don't let the request wait for the timeout.
			pkt.Cmd, pkt.Payload = CmdError, map[string]any{"error": "malformed response"}
		}
		// Only metadata is logged: payloads contain messages, names and tokens.
		c.log.Trace().Uint8("cmd", pkt.Cmd).Int16("opcode", pkt.Opcode).Uint16("seq", pkt.Seq).Msg("Received packet")
		switch pkt.Cmd {
		case CmdResponse, CmdError:
			c.lock.Lock()
			ch := c.pending[pkt.Seq]
			delete(c.pending, pkt.Seq)
			c.lock.Unlock()
			if ch != nil {
				ch <- pkt
			}
		case CmdRequest:
			switch pkt.Opcode {
			case opPing:
				go c.pong(pkt.Seq)
			case OpNotifAttach:
				body := toMap(pkt.Payload)
				for _, key := range []string{"fileId", "videoId", "audioId"} {
					c.markReady(toInt(body[key]))
				}
			default:
				select {
				case c.events <- pkt:
				default:
					// Missed messages are fetched after reconnecting.
					c.log.Error().Msg("Event buffer is full, reconnecting")
					return
				}
			}
		}
	}
}

// eventLoop is separate from readLoop so that event handlers can wait for responses.
func (c *Client) eventLoop() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case pkt := <-c.events:
			if c.onEvent != nil {
				c.handleEvent(pkt)
			}
		}
	}
}

func (c *Client) handleEvent(pkt *Packet) {
	defer func() {
		if err := recover(); err != nil {
			// The panic value isn't logged, because it may contain a part of the payload.
			c.log.Error().Int16("opcode", pkt.Opcode).Type("panic_type", err).Msg("Panic in event handler")
		}
	}()
	c.onEvent(pkt)
}

func (c *Client) pong(seq uint16) {
	if data, err := EncodePacket(CmdResponse, seq, opPing, nil); err == nil {
		_ = c.conn.Write(c.ctx, websocket.MessageBinary, data)
	}
}

func (c *Client) pingLoop() {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			// interactive=false: the user isn't looking at the chats, so don't show them as online.
			_, err := c.request(c.ctx, opPing, map[string]any{"interactive": false})
			var se *ServerError
			if err != nil && !errors.As(err, &se) {
				c.log.Warn().Err(err).Msg("Ping failed, closing connection")
				c.Close()
				return
			}
		}
	}
}

// expectReady registers an uploaded attachment before the upload, so that an early notification isn't missed.
func (c *Client) expectReady(id int64) (wait func(context.Context, time.Duration)) {
	ch := make(chan struct{})
	c.lock.Lock()
	c.ready[id] = ch
	c.lock.Unlock()
	return func(ctx context.Context, timeout time.Duration) {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-ch:
		case <-timer.C:
		case <-ctx.Done():
		case <-c.ctx.Done():
		}
		c.markReady(id)
	}
}

func (c *Client) markReady(id int64) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if ch, ok := c.ready[id]; ok {
		close(ch)
		delete(c.ready, id)
	}
}

// nextCID returns a unique client message ID.
func (c *Client) nextCID() int64 {
	for {
		prev := c.lastCID.Load()
		next := max(time.Now().UnixMilli(), prev+1)
		if c.lastCID.CompareAndSwap(prev, next) {
			return next
		}
	}
}
