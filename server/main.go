package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	maxNickLength   = 24
	maxMessageBytes = 18 << 20
	sendBufferSize  = 64
	writeWait       = 10 * time.Second
	pongWait        = 60 * time.Second
	pingPeriod      = (pongWait * 9) / 10
	inviteTTL       = 10 * time.Minute
)

var (
	roomIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	upgrader      = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin:     originAllowed,
	}
)

type hub struct {
	mu      sync.Mutex
	rooms   map[string]*room
	invites map[string]invite
}

type invite struct {
	token     string
	roomID    string
	expiresAt time.Time
}

type room struct {
	id      string
	mu      sync.RWMutex
	clients map[*client]struct{}
}

type client struct {
	id        string
	nick      string
	room      *room
	conn      *websocket.Conn
	send      chan []byte
	closeOnce sync.Once
}

type userInfo struct {
	ID   string `json:"id"`
	Nick string `json:"nick"`
}

type serverEvent struct {
	Type        string     `json:"type"`
	RoomID      string     `json:"roomId,omitempty"`
	UserID      string     `json:"userId,omitempty"`
	Nick        string     `json:"nick,omitempty"`
	Users       []userInfo `json:"users,omitempty"`
	MessageID   string     `json:"messageId,omitempty"`
	SenderID    string     `json:"senderId,omitempty"`
	SenderNick  string     `json:"senderNick,omitempty"`
	ReaderID    string     `json:"readerId,omitempty"`
	ReaderNick  string     `json:"readerNick,omitempty"`
	IV          string     `json:"iv,omitempty"`
	Ciphertext  string     `json:"ciphertext,omitempty"`
	SentAt      int64      `json:"sentAt,omitempty"`
	ReadAt      int64      `json:"readAt,omitempty"`
	InviteToken string     `json:"inviteToken,omitempty"`
	ExpiresAt   int64      `json:"expiresAt,omitempty"`
	Reason      string     `json:"reason,omitempty"`
}

type clientEvent struct {
	Type       string `json:"type"`
	MessageID  string `json:"messageId,omitempty"`
	IV         string `json:"iv,omitempty"`
	Ciphertext string `json:"ciphertext,omitempty"`
}

func main() {
	addr := flag.String("addr", envOrDefault("ADDR", ":8080"), "HTTP listen address")
	staticDir := flag.String("static", envOrDefault("WEB_DIST", "web/dist"), "Vue build output directory")
	flag.Parse()

	h := &hub{rooms: make(map[string]*room)}
	h.invites = make(map[string]invite)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/rooms", h.createRoomHandler)
	mux.HandleFunc("GET /api/health", healthHandler)
	mux.HandleFunc("GET /ws", h.websocketHandler)
	mux.Handle("/", spaHandler(*staticDir))

	log.Printf("chat server listening on %s", *addr)
	if err := http.ListenAndServe(*addr, withSecurityHeaders(mux)); err != nil {
		log.Fatal(err)
	}
}

func (h *hub) createRoomHandler(w http.ResponseWriter, r *http.Request) {
	roomID, err := randomID(14)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to allocate room"})
		return
	}
	inv, err := h.createInvite(roomID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to allocate invite"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"roomId":      roomID,
		"inviteToken": inv.token,
		"expiresAt":   inv.expiresAt.UnixMilli(),
	})
}

func healthHandler(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *hub) websocketHandler(w http.ResponseWriter, r *http.Request) {
	roomID := strings.TrimSpace(r.URL.Query().Get("room"))
	nick := normalizeNick(r.URL.Query().Get("nick"))
	inviteToken := strings.TrimSpace(r.URL.Query().Get("invite"))

	if !roomIDPattern.MatchString(roomID) {
		http.Error(w, "invalid room id", http.StatusBadRequest)
		return
	}
	if err := h.consumeInvite(roomID, inviteToken); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if nick == "" {
		http.Error(w, "invalid nickname", http.StatusBadRequest)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("websocket upgrade failed: %v", err)
		return
	}

	userID, err := randomID(12)
	if err != nil {
		_ = conn.Close()
		return
	}

	rm := h.getRoom(roomID)
	c := &client{
		id:   userID,
		nick: nick,
		room: rm,
		conn: conn,
		send: make(chan []byte, sendBufferSize),
	}

	users := rm.add(c)
	c.enqueue(serverEvent{Type: "welcome", RoomID: roomID, UserID: c.id, Users: users})
	rm.broadcast(serverEvent{Type: "user_joined", UserID: c.id, Nick: c.nick, Users: users}, c)

	go c.writePump()
	c.readPump(h)
}

func (h *hub) getRoom(id string) *room {
	h.mu.Lock()
	defer h.mu.Unlock()

	if existing, ok := h.rooms[id]; ok {
		return existing
	}
	rm := &room{id: id, clients: make(map[*client]struct{})}
	h.rooms[id] = rm
	return rm
}

func (h *hub) deleteRoomIfEmpty(rm *room) {
	rm.mu.RLock()
	empty := len(rm.clients) == 0
	rm.mu.RUnlock()
	if !empty {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	rm.mu.RLock()
	stillEmpty := len(rm.clients) == 0
	rm.mu.RUnlock()
	if stillEmpty {
		delete(h.rooms, rm.id)
	}
}

func (r *room) add(c *client) []userInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients[c] = struct{}{}
	return r.usersLocked()
}

func (r *room) remove(c *client) ([]userInfo, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.clients, c)
	c.closeSend()
	return r.usersLocked(), len(r.clients) == 0
}

func (r *room) usersLocked() []userInfo {
	users := make([]userInfo, 0, len(r.clients))
	for c := range r.clients {
		users = append(users, userInfo{ID: c.id, Nick: c.nick})
	}
	return users
}

func (r *room) broadcast(event serverEvent, except *client) {
	payload, err := json.Marshal(event)
	if err != nil {
		return
	}

	r.mu.RLock()
	clients := make([]*client, 0, len(r.clients))
	for c := range r.clients {
		if c != except {
			clients = append(clients, c)
		}
	}
	r.mu.RUnlock()

	for _, c := range clients {
		select {
		case c.send <- payload:
		default:
			_ = c.conn.Close()
		}
	}
}

func (c *client) readPump(h *hub) {
	defer func() {
		users, empty := c.room.remove(c)
		if !empty {
			c.room.broadcast(serverEvent{Type: "user_left", UserID: c.id, Nick: c.nick, Users: users}, nil)
		}
		h.deleteRoomIfEmpty(c.room)
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(maxMessageBytes)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		_, payload, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("websocket read error: %v", err)
			}
			return
		}

		var event clientEvent
		if err := json.Unmarshal(payload, &event); err != nil {
			c.enqueue(serverEvent{Type: "error", Reason: "invalid json"})
			continue
		}

		switch event.Type {
		case "create_invite":
			inv, err := h.createInvite(c.room.id)
			if err != nil {
				c.enqueue(serverEvent{Type: "error", Reason: "failed to create invite"})
				continue
			}
			c.enqueue(serverEvent{
				Type:        "invite_created",
				RoomID:      c.room.id,
				InviteToken: inv.token,
				ExpiresAt:   inv.expiresAt.UnixMilli(),
			})
		case "chat":
			if err := validateChatEvent(event); err != nil {
				c.enqueue(serverEvent{Type: "error", Reason: err.Error()})
				continue
			}
			c.room.broadcast(serverEvent{
				Type:       "chat",
				RoomID:     c.room.id,
				MessageID:  event.MessageID,
				SenderID:   c.id,
				SenderNick: c.nick,
				IV:         event.IV,
				Ciphertext: event.Ciphertext,
				SentAt:     time.Now().UnixMilli(),
			}, nil)
		case "read":
			if !validClientID(event.MessageID) {
				c.enqueue(serverEvent{Type: "error", Reason: "invalid message id"})
				continue
			}
			c.room.broadcast(serverEvent{
				Type:       "read",
				RoomID:     c.room.id,
				MessageID:  event.MessageID,
				ReaderID:   c.id,
				ReaderNick: c.nick,
				ReadAt:     time.Now().UnixMilli(),
			}, nil)
		default:
			c.enqueue(serverEvent{Type: "error", Reason: "unknown event type"})
		}
	}
}

func (h *hub) createInvite(roomID string) (invite, error) {
	if !roomIDPattern.MatchString(roomID) {
		return invite{}, errors.New("invalid room id")
	}
	token, err := randomID(24)
	if err != nil {
		return invite{}, err
	}
	inv := invite{
		token:     token,
		roomID:    roomID,
		expiresAt: time.Now().Add(inviteTTL),
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.cleanupExpiredInvitesLocked(time.Now())
	h.invites[token] = inv
	return inv, nil
}

func (h *hub) consumeInvite(roomID string, token string) error {
	if !validClientID(token) {
		return errors.New("invite expired or missing")
	}

	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cleanupExpiredInvitesLocked(now)

	inv, ok := h.invites[token]
	if !ok || inv.roomID != roomID || now.After(inv.expiresAt) {
		delete(h.invites, token)
		return errors.New("invite expired or missing")
	}
	delete(h.invites, token)
	return nil
}

func (h *hub) cleanupExpiredInvitesLocked(now time.Time) {
	for token, inv := range h.invites {
		if now.After(inv.expiresAt) {
			delete(h.invites, token)
		}
	}
}

func (c *client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()

	for {
		select {
		case payload, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, payload); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (c *client) enqueue(event serverEvent) {
	payload, err := json.Marshal(event)
	if err != nil {
		return
	}
	select {
	case c.send <- payload:
	default:
		_ = c.conn.Close()
	}
}

func (c *client) closeSend() {
	c.closeOnce.Do(func() {
		close(c.send)
	})
}

func validateChatEvent(event clientEvent) error {
	if !validClientID(event.MessageID) {
		return errors.New("invalid message id")
	}
	if event.IV == "" || event.Ciphertext == "" {
		return errors.New("missing encrypted payload")
	}
	if len(event.IV) > 128 || len(event.Ciphertext) > maxMessageBytes {
		return errors.New("encrypted payload too large")
	}
	return nil
}

func validClientID(id string) bool {
	if len(id) < 8 || len(id) > 96 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if originInAllowList(origin) {
		return true
	}

	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	requestHost := hostnameOnly(r.Host)
	originHost := parsed.Hostname()
	if originHost == requestHost {
		return true
	}
	return isLocalhost(originHost) && isLocalhost(requestHost)
}

func originInAllowList(origin string) bool {
	raw := os.Getenv("ALLOWED_ORIGINS")
	if raw == "" {
		return false
	}
	for _, item := range strings.Split(raw, ",") {
		allowed := strings.TrimSpace(item)
		if allowed == "*" || allowed == origin {
			return true
		}
	}
	return false
}

func hostnameOnly(host string) string {
	hostname, _, err := net.SplitHostPort(host)
	if err == nil {
		return hostname
	}
	return strings.Trim(host, "[]")
}

func isLocalhost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func normalizeNick(input string) string {
	nick := strings.TrimSpace(input)
	if nick == "" {
		return ""
	}
	runes := []rune(nick)
	if len(runes) > maxNickLength {
		runes = runes[:maxNickLength]
	}
	return string(runes)
}

func randomID(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func spaHandler(staticDir string) http.Handler {
	files := http.FileServer(http.Dir(staticDir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/ws" {
			http.NotFound(w, r)
			return
		}

		path := filepath.Clean(strings.TrimPrefix(r.URL.Path, "/"))
		if path == "." {
			path = "index.html"
		}
		fullPath := filepath.Join(staticDir, path)
		if info, err := os.Stat(fullPath); err == nil && !info.IsDir() {
			if path == "index.html" {
				w.Header().Set("Cache-Control", "no-store")
			}
			files.ServeHTTP(w, r)
			return
		}

		indexPath := filepath.Join(staticDir, "index.html")
		if _, err := os.Stat(indexPath); err != nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, "frontend build not found at %s\nrun: cd web && npm install && npm run build\n", staticDir)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFile(w, r, indexPath)
	})
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
