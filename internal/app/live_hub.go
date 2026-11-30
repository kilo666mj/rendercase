package app

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kilo666mj/rendercase/internal/store"
)

const (
	liveSubBuffer       = 256
	liveEventBatch      = 500
	liveMaxStreams      = 100
	liveMaxUserStreams  = 5
	livePresenceTTL     = 45 * time.Second
	liveSweepInterval   = 10 * time.Second
	liveRatePerSecond   = 20.0
	liveRateBurst       = 40.0
	liveReconnectMin    = time.Second
	liveReconnectMax    = 30 * time.Second
	liveListenerTimeout = 10 * time.Second
)

// Stream timers are variables so tests can shorten them.
var (
	liveHeartbeat     = 15 * time.Second
	liveAccessRecheck = time.Minute
)

var errLiveTooManyStreams = errors.New("too many open live doc connections")

type liveMessage struct {
	event string
	id    int64
	data  []byte
}

type liveSub struct {
	ch     chan liveMessage
	userID string
	seq    int64
	closed bool
}

type liveTopic struct {
	mu   sync.Mutex
	subs map[*liveSub]struct{}
}

// livePresenceNote is the NOTIFY payload that carries one tab's presence to
// every replica. Field names are short because payloads are size-limited.
type livePresenceNote struct {
	Artifact string `json:"a"`
	User     string `json:"u"`
	Name     string `json:"n"`
	Client   string `json:"c"`
	Block    string `json:"b,omitempty"`
	Leased   bool   `json:"l,omitempty"`
	Leave    bool   `json:"x,omitempty"`
}

type livePresenceEntry struct {
	ClientID string         `json:"client_id"`
	User     store.LiveUser `json:"user"`
	BlockID  string         `json:"block_id,omitempty"`
	Leased   bool           `json:"leased,omitempty"`
	seen     time.Time
}

type liveRate struct {
	tokens float64
	last   time.Time
}

// liveHub fans applied ops, state changes and presence out to this replica's
// event-stream subscribers. Other replicas reach it through LISTEN/NOTIFY.
type liveHub struct {
	s         *Server
	listening atomic.Bool
	mu        sync.Mutex
	topics    map[string]*liveTopic
	presence  map[string]map[string]*livePresenceEntry
	rates     map[string]*liveRate
}

func (s *Server) live() *liveHub {
	s.liveOnce.Do(func() {
		s.liveHub = &liveHub{s: s, topics: map[string]*liveTopic{}, presence: map[string]map[string]*livePresenceEntry{}, rates: map[string]*liveRate{}}
	})
	return s.liveHub
}

// RunLive listens for live doc notifications until ctx ends. Without it this
// replica still accepts writes, but its event streams deliver nothing.
func (s *Server) RunLive(ctx context.Context) {
	h := s.live()
	go h.sweep(ctx)
	// Open streams would otherwise hold a graceful shutdown until its deadline.
	defer h.closeAll()
	delay := liveReconnectMin
	first := true
	for ctx.Err() == nil {
		started := time.Now()
		err := h.listen(ctx, !first)
		first = false
		if ctx.Err() != nil {
			return
		}
		s.log.Error("live doc listener stopped; reconnecting", "error", err, "delay", delay.String())
		if time.Since(started) > time.Minute {
			delay = liveReconnectMin
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, liveReconnectMax)
	}
}

func (h *liveHub) listen(ctx context.Context, reconnected bool) (err error) {
	connectCtx, cancel := context.WithTimeout(ctx, liveListenerTimeout)
	conn, err := pgx.ConnectConfig(connectCtx, h.s.db.Pool.Config().ConnConfig.Copy())
	cancel()
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if closeErr := conn.Close(closeCtx); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	for _, channel := range []string{store.LiveChannelOps, store.LiveChannelState, store.LiveChannelPresence} {
		if _, err = conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
			return err
		}
	}
	h.listening.Store(true)
	defer h.listening.Store(false)
	if reconnected {
		// Notifications sent while disconnected are lost, so every reader refetches.
		h.resetAll(ctx)
	}
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		switch n.Channel {
		case store.LiveChannelOps:
			if i := strings.LastIndexByte(n.Payload, ':'); i > 0 {
				h.deliver(ctx, n.Payload[:i])
			}
		case store.LiveChannelState:
			h.broadcastState(ctx, n.Payload)
		case store.LiveChannelPresence:
			var note livePresenceNote
			if json.Unmarshal([]byte(n.Payload), &note) == nil && note.Artifact != "" && note.Client != "" {
				h.notePresence(note)
			}
		}
	}
}

func (h *liveHub) topic(artifactID string) *liveTopic {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.topics[artifactID]
}

// send queues a message without blocking. A reader that cannot keep up is
// dropped; its browser reconnects and resumes from its last sequence number.
func (t *liveTopic) send(sub *liveSub, m liveMessage) {
	if sub.closed {
		return
	}
	select {
	case sub.ch <- m:
	default:
		sub.closed = true
		close(sub.ch)
		delete(t.subs, sub)
	}
}

func liveJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func (t *liveTopic) reset(sub *liveSub, seq int64) {
	sub.seq = seq
	t.send(sub, liveMessage{event: "reset", data: liveJSON(map[string]int64{"seq": seq})})
}

func (h *liveHub) subscribe(ctx context.Context, artifactID, userID string, since int64) (*liveSub, error) {
	doc, err := h.s.db.LiveDoc(ctx, artifactID)
	if err != nil {
		return nil, notFoundAs(err, errLiveNotFound)
	}
	sub := &liveSub{ch: make(chan liveMessage, liveSubBuffer), userID: userID, seq: since}
	// Read before taking the topic lock: presenceJSON needs h.mu, which is
	// always taken before a topic's lock.
	presence := h.presenceJSON(artifactID)
	h.mu.Lock()
	t := h.topics[artifactID]
	if t == nil {
		t = &liveTopic{subs: map[*liveSub]struct{}{}}
		h.topics[artifactID] = t
	}
	t.mu.Lock()
	h.mu.Unlock()
	defer t.mu.Unlock()
	mine := 0
	for other := range t.subs {
		if other.userID == userID {
			mine++
		}
	}
	if len(t.subs) >= liveMaxStreams || mine >= liveMaxUserStreams {
		return nil, errLiveTooManyStreams
	}
	t.subs[sub] = struct{}{}
	if since < 0 || since > doc.Seq {
		t.reset(sub, doc.Seq)
	} else if err := h.catchUp(ctx, artifactID, t); err != nil {
		delete(t.subs, sub)
		return nil, err
	}
	if !sub.closed && sub.seq < doc.Seq {
		// The ops this reader needs were pruned from the log.
		t.reset(sub, doc.Seq)
	}
	t.send(sub, liveMessage{event: "presence", data: presence})
	return sub, nil
}

func (h *liveHub) unsubscribe(artifactID string, sub *liveSub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.topics[artifactID]
	if t == nil {
		return
	}
	t.mu.Lock()
	delete(t.subs, sub)
	empty := len(t.subs) == 0
	t.mu.Unlock()
	if empty {
		delete(h.topics, artifactID)
	}
}

func (h *liveHub) deliver(ctx context.Context, artifactID string) {
	t := h.topic(artifactID)
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := h.catchUp(ctx, artifactID, t); err != nil && ctx.Err() == nil {
		h.s.log.Error("deliver live doc ops", "artifact", artifactID, "error", err)
	}
}

// catchUp sends every subscriber the stored ops after its own position. The
// caller holds t.mu, so a reader never receives ops out of order or twice.
func (h *liveHub) catchUp(ctx context.Context, artifactID string, t *liveTopic) error {
	for {
		if len(t.subs) == 0 {
			return nil
		}
		lowest := int64(-1)
		for sub := range t.subs {
			if lowest < 0 || sub.seq < lowest {
				lowest = sub.seq
			}
		}
		events, err := h.s.db.LiveEventsSince(ctx, artifactID, lowest, liveEventBatch)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}
		last := events[len(events)-1].Seq
		for sub := range t.subs {
			for _, e := range events {
				if e.Seq <= sub.seq {
					continue
				}
				if e.Seq != sub.seq+1 {
					t.reset(sub, last)
					break
				}
				sub.seq = e.Seq
				t.send(sub, liveMessage{event: "op", id: e.Seq, data: liveJSON(e)})
				if sub.closed {
					break
				}
			}
		}
		if len(events) < liveEventBatch {
			return nil
		}
	}
}

type liveStateView struct {
	State         string `json:"state"`
	Title         string `json:"title"`
	Seq           int64  `json:"seq"`
	LatestVersion int    `json:"latest_version"`
}

func (h *liveHub) broadcastState(ctx context.Context, artifactID string) {
	t := h.topic(artifactID)
	if t == nil {
		return
	}
	doc, err := h.s.db.LiveDoc(ctx, artifactID)
	if err != nil {
		return
	}
	data := liveJSON(liveStateView{State: doc.State, Title: doc.Title, Seq: doc.Seq, LatestVersion: doc.LatestVersion})
	t.mu.Lock()
	defer t.mu.Unlock()
	for sub := range t.subs {
		t.send(sub, liveMessage{event: "state", data: data})
	}
}

func (h *liveHub) resetAll(ctx context.Context) {
	h.mu.Lock()
	ids := make([]string, 0, len(h.topics))
	for id := range h.topics {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		t := h.topic(id)
		if t == nil {
			continue
		}
		doc, err := h.s.db.LiveDoc(ctx, id)
		t.mu.Lock()
		for sub := range t.subs {
			if err != nil {
				sub.closed = true
				close(sub.ch)
				delete(t.subs, sub)
				continue
			}
			t.reset(sub, doc.Seq)
		}
		t.mu.Unlock()
	}
}

func (h *liveHub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, t := range h.topics {
		t.mu.Lock()
		for sub := range t.subs {
			if !sub.closed {
				sub.closed = true
				close(sub.ch)
			}
		}
		t.subs = map[*liveSub]struct{}{}
		t.mu.Unlock()
		delete(h.topics, id)
	}
}

func (h *liveHub) notePresence(note livePresenceNote) {
	h.mu.Lock()
	entries := h.presence[note.Artifact]
	if note.Leave {
		delete(entries, note.Client)
		if len(entries) == 0 {
			delete(h.presence, note.Artifact)
		}
	} else {
		if entries == nil {
			entries = map[string]*livePresenceEntry{}
			h.presence[note.Artifact] = entries
		}
		entries[note.Client] = &livePresenceEntry{ClientID: note.Client, User: store.LiveUser{ID: note.User, DisplayName: note.Name}, BlockID: note.Block, Leased: note.Leased, seen: time.Now()}
	}
	h.mu.Unlock()
	h.broadcastPresence(note.Artifact)
}

func (h *liveHub) presenceJSON(artifactID string) []byte {
	h.mu.Lock()
	list := make([]livePresenceEntry, 0, len(h.presence[artifactID]))
	for _, e := range h.presence[artifactID] {
		list = append(list, *e)
	}
	h.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].ClientID < list[j].ClientID })
	return liveJSON(map[string]any{"clients": list})
}

func (h *liveHub) broadcastPresence(artifactID string) {
	t := h.topic(artifactID)
	if t == nil {
		return
	}
	data := h.presenceJSON(artifactID)
	t.mu.Lock()
	defer t.mu.Unlock()
	for sub := range t.subs {
		t.send(sub, liveMessage{event: "presence", data: data})
	}
}

func (h *liveHub) sweep(ctx context.Context) {
	ticker := time.NewTicker(liveSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			var changed []string
			h.mu.Lock()
			for artifactID, entries := range h.presence {
				before := len(entries)
				for client, e := range entries {
					if now.Sub(e.seen) > livePresenceTTL {
						delete(entries, client)
					}
				}
				if len(entries) != before {
					changed = append(changed, artifactID)
				}
				if len(entries) == 0 {
					delete(h.presence, artifactID)
				}
			}
			for key, r := range h.rates {
				if now.Sub(r.last) > time.Minute {
					delete(h.rates, key)
				}
			}
			h.mu.Unlock()
			for _, artifactID := range changed {
				h.broadcastPresence(artifactID)
			}
		}
	}
}

// allow applies a per-client token bucket to write requests on this replica.
func (h *liveHub) allow(key string) bool {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.rates[key]
	if r == nil {
		r = &liveRate{tokens: liveRateBurst, last: now}
		h.rates[key] = r
	}
	r.tokens = min(liveRateBurst, r.tokens+now.Sub(r.last).Seconds()*liveRatePerSecond)
	r.last = now
	if r.tokens < 1 {
		return false
	}
	r.tokens--
	return true
}
