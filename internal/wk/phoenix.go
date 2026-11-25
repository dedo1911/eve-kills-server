package wk

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// The Phoenix Channels wire protocol, as wanderer-kills' clients speak it:
// Wanderer with vsn=2.0.0 (frames are arrays [join_ref, ref, topic, event,
// payload]), wanderer-notifier with vsn=1.0.0 (frames are objects {topic,
// event, payload, ref}). One topic exists, killmails:lobby.

const (
	lobby = "killmails:lobby"
	// idleTimeout closes a socket that sent nothing, pings included, for
	// this long, as Phoenix did.
	idleTimeout = 60 * time.Second
	// Subscription limits and ID ranges of wanderer-kills.
	maxSystems    = 10_000
	maxCharacters = 50_000
)

// message is one Phoenix frame. The refs are whatever JSON the client
// sent (strings from phoenix.js and WebSockex, integers from
// phoenix_gen_socket_client) and go back verbatim, as Phoenix does.
type message struct {
	JoinRef json.RawMessage
	Ref     json.RawMessage
	Topic   string
	Event   string
	Payload json.RawMessage
}

// rawRef keeps a ref as sent; a missing one is null.
func rawRef(r json.RawMessage) json.RawMessage {
	if len(r) == 0 {
		return json.RawMessage("null")
	}
	return r
}

func isNull(r json.RawMessage) bool { return len(r) == 0 || string(r) == "null" }

func decode(b []byte, v2 bool) (message, error) {
	var m message
	if v2 {
		var arr []json.RawMessage
		if err := json.Unmarshal(b, &arr); err != nil || len(arr) != 5 {
			return m, errors.New("not a V2 frame")
		}
		m.JoinRef, m.Ref = arr[0], arr[1]
		if err := json.Unmarshal(arr[2], &m.Topic); err != nil {
			return m, err
		}
		if err := json.Unmarshal(arr[3], &m.Event); err != nil {
			return m, err
		}
		m.Payload = arr[4]
		return m, nil
	}
	var o struct {
		Topic   string          `json:"topic"`
		Event   string          `json:"event"`
		Payload json.RawMessage `json:"payload"`
		Ref     json.RawMessage `json:"ref"`
		JoinRef json.RawMessage `json:"join_ref"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return m, err
	}
	return message{JoinRef: o.JoinRef, Ref: o.Ref, Topic: o.Topic, Event: o.Event, Payload: o.Payload}, nil
}

func encode(m message, v2 bool) []byte {
	if m.Payload == nil {
		m.Payload = json.RawMessage("{}")
	}
	if v2 {
		b, _ := json.Marshal([]any{rawRef(m.JoinRef), rawRef(m.Ref), m.Topic, m.Event, m.Payload})
		return b
	}
	b, _ := json.Marshal(struct {
		Ref     json.RawMessage `json:"ref"`
		Event   string          `json:"event"`
		Payload json.RawMessage `json:"payload"`
		Topic   string          `json:"topic"`
	}{rawRef(m.Ref), m.Event, m.Payload, m.Topic})
	return b
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:    16 << 10,
	WriteBufferSize:   16 << 10,
	EnableCompression: true,
	// wanderer-notifier sends Origin: http://localhost; wanderer-kills
	// did not check it either.
	CheckOrigin: func(*http.Request) bool { return true },
}

// conn is one socket.
type conn struct {
	s   *Server
	ws  *websocket.Conn
	v2  bool
	out chan []byte
	ctx context.Context

	mu         sync.Mutex
	joined     bool
	joinRef    json.RawMessage
	subID      string
	systems    map[int64]bool
	characters map[int64]bool
}

func (s *Server) socket(w http.ResponseWriter, r *http.Request) {
	v2 := r.URL.Query().Get("vsn") == "2.0.0"
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	kind := "v1"
	if v2 {
		kind = "v2"
	}
	s.Metrics.connections.WithLabelValues(kind).Inc()
	defer s.Metrics.connections.WithLabelValues(kind).Dec()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	c := &conn{s: s, ws: ws, v2: v2, out: make(chan []byte, 256), ctx: ctx,
		systems: map[int64]bool{}, characters: map[int64]bool{}}
	defer ws.Close()

	sub := s.Hub.Subscribe(c.wants)
	defer s.Hub.Unsubscribe(sub)
	go c.writeLoop(cancel)
	go c.liveLoop(sub, cancel)
	c.readLoop()
}

// wants is the hub filter: the killmails of the subscribed systems; with
// no system, those of the subscribed characters. That is how
// wanderer-kills picked its topics.
func (c *conn) wants(k *Shaped) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.joined {
		return false
	}
	if len(c.systems) > 0 {
		return c.systems[k.SystemID]
	}
	for _, id := range k.Characters {
		if c.characters[id] {
			return true
		}
	}
	return false
}

func (c *conn) readLoop() {
	c.ws.SetReadLimit(4 << 20)
	c.ws.SetReadDeadline(time.Now().Add(idleTimeout))
	c.ws.SetPingHandler(func(data string) error {
		c.ws.SetReadDeadline(time.Now().Add(idleTimeout))
		err := c.ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(5*time.Second))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})
	for {
		_, b, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		c.ws.SetReadDeadline(time.Now().Add(idleTimeout))
		m, err := decode(b, c.v2)
		if err != nil {
			c.s.Metrics.frames.WithLabelValues("invalid").Inc()
			c.s.Log.Warn("compat: unreadable Phoenix frame", "v2", c.v2, "err", err, "frame", truncate(b, 200))
			continue
		}
		c.s.Metrics.frames.WithLabelValues(eventLabel(m.Event)).Inc()
		c.handle(m)
	}
}

func truncate(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "..."
	}
	return string(b)
}

func eventLabel(e string) string {
	switch e {
	case "heartbeat", "phx_join", "phx_leave", "subscribe_systems", "unsubscribe_systems",
		"subscribe_characters", "unsubscribe_characters", "get_status":
		return e
	}
	return "other"
}

func (c *conn) writeLoop(cancel context.CancelFunc) {
	defer cancel()
	for {
		select {
		case <-c.ctx.Done():
			// Shutdown or a dropped subscriber. A joined channel is closed
			// first with phx_close, as Phoenix closes a channel that ends:
			// Wanderer's client reacts to that at once (handle_channel_closed,
			// then a reconnect), while it may not notice the socket going
			// away until its 15-minute silence check. Closing the socket
			// then ends the read loop.
			c.mu.Lock()
			joined, joinRef := c.joined, c.joinRef
			c.mu.Unlock()
			if joined {
				c.ws.SetWriteDeadline(time.Now().Add(time.Second))
				c.ws.WriteMessage(websocket.TextMessage,
					encode(message{JoinRef: joinRef, Ref: joinRef, Topic: lobby, Event: "phx_close"}, c.v2))
			}
			c.ws.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseGoingAway, ""), time.Now().Add(time.Second))
			c.ws.Close()
			return
		case b := <-c.out:
			c.ws.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if err := c.ws.WriteMessage(websocket.TextMessage, b); err != nil {
				c.ws.Close()
				return
			}
		}
	}
}

// send queues a frame, giving up when the socket is gone.
func (c *conn) send(m message) bool {
	select {
	case c.out <- encode(m, c.v2):
		return true
	case <-c.ctx.Done():
		return false
	}
}

func (c *conn) liveLoop(sub *Sub, cancel context.CancelFunc) {
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-sub.Done():
			// Dropped by the hub for falling behind, or the hub stopped:
			// the write loop closes the channel and the socket, and the
			// client reconnects and gets a preload.
			cancel()
			return
		case k := <-sub.C:
			if c.push(k.SystemID, []*Shaped{k}, false) {
				c.s.Metrics.pushed.WithLabelValues("websocket").Inc()
			}
		}
	}
}

// push sends a killmail_update.
func (c *conn) push(system int64, kills []*Shaped, preload bool) bool {
	list := make([]json.RawMessage, len(kills))
	for i, k := range kills {
		list[i] = k.JSON
	}
	payload, _ := json.Marshal(map[string]any{
		"system_id": system, "killmails": list, "timestamp": now(), "preload": preload,
	})
	c.mu.Lock()
	joinRef := c.joinRef
	joined := c.joined
	c.mu.Unlock()
	if !joined {
		return false
	}
	return c.send(message{JoinRef: joinRef, Topic: lobby, Event: "killmail_update", Payload: payload})
}

func (c *conn) reply(m message, ok bool, response any) {
	status := "ok"
	if !ok {
		status = "error"
	}
	payload, _ := json.Marshal(map[string]any{"status": status, "response": response})
	c.send(message{JoinRef: m.JoinRef, Ref: m.Ref, Topic: m.Topic, Event: "phx_reply", Payload: payload})
}

func (c *conn) handle(m message) {
	if m.Topic == "phoenix" {
		if m.Event == "heartbeat" {
			c.reply(m, true, struct{}{})
		}
		return
	}
	if m.Topic != lobby {
		if m.Event == "phx_join" {
			c.reply(m, false, map[string]string{"reason": "unmatched topic"})
		}
		return
	}
	c.mu.Lock()
	joined := c.joined
	c.mu.Unlock()
	if m.Event == "phx_join" {
		c.join(m)
		return
	}
	if !joined {
		c.reply(m, false, map[string]string{"reason": "unmatched topic"})
		return
	}
	var p struct {
		Systems      []json.Number `json:"systems"`
		CharacterIDs []json.Number `json:"character_ids"`
	}
	json.Unmarshal(m.Payload, &p)
	switch m.Event {
	case "phx_leave":
		c.mu.Lock()
		c.joined = false
		joinRef := c.joinRef
		c.systems, c.characters = map[int64]bool{}, map[int64]bool{}
		c.mu.Unlock()
		c.reply(m, true, struct{}{})
		c.send(message{JoinRef: joinRef, Ref: joinRef, Topic: lobby, Event: "phx_close"})
	case "subscribe_systems", "unsubscribe_systems":
		ids, err := validate(p.Systems, 1, 50_000_000, maxSystems, "system")
		if err != nil {
			c.reply(m, false, map[string]string{"reason": err.Error()})
			return
		}
		c.mu.Lock()
		var changed []int64
		for _, id := range ids {
			if (m.Event == "subscribe_systems") != c.systems[id] {
				changed = append(changed, id)
				if m.Event == "subscribe_systems" {
					c.systems[id] = true
				} else {
					delete(c.systems, id)
				}
			}
		}
		if len(c.systems) > maxSystems {
			for _, id := range changed {
				delete(c.systems, id)
			}
			c.mu.Unlock()
			c.reply(m, false, map[string]string{"reason": fmt.Sprintf("too many systems (max: %d)", maxSystems)})
			return
		}
		all := keys(c.systems)
		c.mu.Unlock()
		switch {
		case len(changed) == 0 && m.Event == "subscribe_systems":
			c.reply(m, true, map[string]string{"message": "Already subscribed to all requested systems"})
		case len(changed) == 0:
			c.reply(m, true, map[string]string{"message": "Not subscribed to any of the requested systems"})
		default:
			c.reply(m, true, map[string]any{"subscribed_systems": all})
		}
		if m.Event == "subscribe_systems" && len(changed) > 0 {
			go c.preload(changed)
		}
	case "subscribe_characters", "unsubscribe_characters":
		ids, err := validate(p.CharacterIDs, 90_000_000, 3_000_000_000, maxCharacters, "character")
		if err != nil {
			c.reply(m, false, map[string]string{"reason": err.Error()})
			return
		}
		c.mu.Lock()
		for _, id := range ids {
			if m.Event == "subscribe_characters" {
				c.characters[id] = true
			} else {
				delete(c.characters, id)
			}
		}
		all := keys(c.characters)
		c.mu.Unlock()
		c.reply(m, true, map[string]any{"subscribed_characters": all})
	case "get_status":
		c.mu.Lock()
		resp := map[string]any{
			"subscription_id":       c.subID,
			"subscribed_systems":    keys(c.systems),
			"subscribed_characters": keys(c.characters),
		}
		c.mu.Unlock()
		c.reply(m, true, resp)
	default:
		c.reply(m, false, map[string]string{"reason": "unknown event"})
	}
}

// join subscribes the channel. A second join replaces the subscription,
// as wanderer-notifier expects when its tracked systems change.
func (c *conn) join(m message) {
	var p struct {
		Systems      []json.Number `json:"systems"`
		CharacterIDs []json.Number `json:"character_ids"`
	}
	if len(m.Payload) > 0 {
		if err := json.Unmarshal(m.Payload, &p); err != nil {
			c.reply(m, false, map[string]string{"reason": "invalid join payload"})
			return
		}
	}
	systems, err := validate(p.Systems, 1, 50_000_000, maxSystems, "system")
	if err == nil {
		var chars []int64
		chars, err = validate(p.CharacterIDs, 90_000_000, 3_000_000_000, maxCharacters, "character")
		if err == nil {
			c.mu.Lock()
			c.joined = true
			c.joinRef = m.JoinRef
			if isNull(c.joinRef) {
				c.joinRef = m.Ref
			}
			c.subID = newID()
			c.systems, c.characters = map[int64]bool{}, map[int64]bool{}
			for _, id := range systems {
				c.systems[id] = true
			}
			for _, id := range chars {
				c.characters[id] = true
			}
			resp := map[string]any{
				"status":                "connected",
				"subscription_id":       c.subID,
				"subscribed_systems":    keys(c.systems),
				"subscribed_characters": keys(c.characters),
			}
			c.mu.Unlock()
			c.reply(m, true, resp)
			if len(systems) > 0 {
				go c.preload(systems)
			}
			return
		}
	}
	c.reply(m, false, map[string]string{"reason": err.Error()})
}

// preload sends, for each system, its killmails of the last day, one
// killmail_update per system with preload true.
func (c *conn) preload(systems []int64) {
	c.s.Metrics.preloads.Inc()
	ctx, cancel := context.WithTimeout(c.ctx, c.s.LookupTimeout)
	bySystem := c.s.Hub.Preload(ctx, systems, c.s.PreloadPerSystem)
	cancel()
	for _, system := range systems {
		kills := bySystem[system]
		if len(kills) == 0 {
			continue
		}
		c.mu.Lock()
		still := c.systems[system]
		c.mu.Unlock()
		if !still {
			continue
		}
		if !c.push(system, kills, true) {
			return
		}
		c.s.Metrics.pushed.WithLabelValues("preload").Add(float64(len(kills)))
	}
}

// validate reads IDs the way wanderer-kills did: integers in range, at most
// limit of them; one bad ID fails them all.
func validate(raw []json.Number, lo, hi int64, limit int, what string) ([]int64, error) {
	if len(raw) > limit {
		return nil, fmt.Errorf("too many %ss (max: %d)", what, limit)
	}
	out := make([]int64, 0, len(raw))
	for _, n := range raw {
		id, err := n.Int64()
		if err != nil || id < lo || id > hi {
			return nil, fmt.Errorf("invalid %s IDs", what)
		}
		out = append(out, id)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func keys(m map[int64]bool) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
