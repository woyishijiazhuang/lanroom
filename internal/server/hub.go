package server

import (
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	wsWriteWait  = 10 * time.Second
	wsPongWait   = 70 * time.Second
	wsPingPeriod = 25 * time.Second
	wsMaxMessage = 64 * 1024
)

type OnlineKey struct {
	Type string
	ID   string
}

type wsClient struct {
	hub      *Hub
	conn     *websocket.Conn
	ptype    string
	pid      string
	send     chan []byte
	closeNow chan []byte // final payload; writePump writes it then closes
	done     chan struct{}
	once     sync.Once
}

func newWSClient(h *Hub, conn *websocket.Conn, ptype, pid string) *wsClient {
	return &wsClient{
		hub:      h,
		conn:     conn,
		ptype:    ptype,
		pid:      pid,
		send:     make(chan []byte, 128),
		closeNow: make(chan []byte, 1),
		done:     make(chan struct{}),
	}
}

func (c *wsClient) close() {
	c.once.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

type Hub struct {
	mu           sync.Mutex
	clients      map[*wsClient]struct{}
	upgrader     websocket.Upgrader
	onPresence   func()
	onDeviceGone func(deviceID string)
}

func NewHub() *Hub {
	return &Hub{
		clients: make(map[*wsClient]struct{}),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     sameOrigin,
		},
	}
}

func marshalEvent(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("ws marshal error: %v", err)
		return nil
	}
	return b
}

func (h *Hub) register(c *wsClient) {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	if h.onPresence != nil {
		h.onPresence()
	}
}

func (h *Hub) unregister(c *wsClient) {
	h.mu.Lock()
	_, existed := h.clients[c]
	delete(h.clients, c)
	stillOnline := false
	if existed && c.ptype == "device" {
		for other := range h.clients {
			if other.ptype == "device" && other.pid == c.pid {
				stillOnline = true
				break
			}
		}
	}
	h.mu.Unlock()
	c.close()
	if existed {
		if c.ptype == "device" && !stillOnline && h.onDeviceGone != nil {
			h.onDeviceGone(c.pid)
		}
		if h.onPresence != nil {
			h.onPresence()
		}
	}
}

func (h *Hub) Broadcast(v any) {
	payload := marshalEvent(v)
	if payload == nil {
		return
	}
	h.broadcastRaw(payload)
}

func (h *Hub) broadcastRaw(payload []byte) {
	var slow []*wsClient
	h.mu.Lock()
	for c := range h.clients {
		select {
		case c.send <- payload:
		default:
			slow = append(slow, c)
		}
	}
	h.mu.Unlock()
	for _, c := range slow {
		// Slow consumer: disconnect; it will resync via sync on reconnect.
		go c.hub.unregister(c)
	}
}

func (h *Hub) SendTo(ptype, pid string, v any) {
	payload := marshalEvent(v)
	if payload == nil {
		return
	}
	h.sendRawTo(ptype, pid, payload)
}

func (h *Hub) sendRawTo(ptype, pid string, payload []byte) {
	h.mu.Lock()
	for c := range h.clients {
		if c.ptype == ptype && c.pid == pid {
			select {
			case c.send <- payload:
			default:
			}
		}
	}
	h.mu.Unlock()
}

// Disconnect queues a final event (e.g. session_revoked) and closes all connections of a participant.
func (h *Hub) Disconnect(ptype, pid string, final any) {
	payload := marshalEvent(final)
	h.mu.Lock()
	var targets []*wsClient
	for c := range h.clients {
		if c.ptype == ptype && c.pid == pid {
			targets = append(targets, c)
		}
	}
	h.mu.Unlock()
	for _, c := range targets {
		if payload != nil {
			select {
			case c.closeNow <- payload:
				continue
			default:
			}
		}
		c.close()
	}
}

func (h *Hub) OnlineKeys() []OnlineKey {
	seen := make(map[OnlineKey]struct{})
	h.mu.Lock()
	for c := range h.clients {
		seen[OnlineKey{Type: c.ptype, ID: c.pid}] = struct{}{}
	}
	h.mu.Unlock()
	out := make([]OnlineKey, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	return out
}

func (h *Hub) OnlineSet() map[OnlineKey]bool {
	set := make(map[OnlineKey]bool)
	for _, k := range h.OnlineKeys() {
		set[k] = true
	}
	return set
}

func (h *Hub) CloseAll() {
	h.mu.Lock()
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()
	for _, c := range clients {
		c.close()
	}
}

func (h *Hub) Count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

func (c *wsClient) enqueue(v any) bool {
	payload := marshalEvent(v)
	if payload == nil {
		return false
	}
	select {
	case c.send <- payload:
		return true
	default:
		return false
	}
}

func (c *wsClient) writePump() {
	ticker := time.NewTicker(wsPingPeriod)
	defer func() {
		ticker.Stop()
		c.close()
	}()
	for {
		select {
		case msg := <-c.closeNow:
			_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			_ = c.conn.WriteMessage(websocket.TextMessage, msg)
			return
		case msg := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *wsClient) readPump(onMessage func(c *wsClient, data []byte)) {
	defer c.hub.unregister(c)
	c.conn.SetReadLimit(wsMaxMessage)
	_ = c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
		return nil
	})
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
		onMessage(c, data)
	}
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	p, err := s.authenticate(r)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if !sameOrigin(r) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "非法来源")
		return
	}
	conn, err := s.hub.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // upgrader already wrote the error response
	}
	c := newWSClient(s.hub, conn, p.Type, p.ID)
	if p.Type == "device" {
		_ = s.store.TouchDevice(p.ID, remoteIP(r))
	}
	// Register first, then start pumps. writePump is the only writer to conn.
	s.hub.mu.Lock()
	s.hub.clients[c] = struct{}{}
	s.hub.mu.Unlock()
	if s.hub.onPresence != nil {
		s.hub.onPresence()
	}
	go c.writePump()
	go c.readPump(s.handleWSMessage)
}
