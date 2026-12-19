package watcher

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"textnow-api/internal/textnow"
)

// InboundMessage is a parsed incoming SMS (message_direction == 1).
type InboundMessage struct {
	ID               int64           `json:"id"`
	MessageDirection int             `json:"message_direction"`
	ContactValue     string          `json:"contact_value"`
	Message          string          `json:"message"`
	Date             string          `json:"date"`
	Raw              json.RawMessage `json:"raw,omitempty"`
}

// Options configures the continuous inbound SMS watcher.
type Options struct {
	Interval   time.Duration
	WebhookURL string
	MaxHistory int
}

// Watcher continuously polls TextNow for new incoming messages (direction == 1),
// logs them, keeps a recent buffer, broadcasts them to SSE subscribers, and
// optionally POSTs them to a webhook URL.
type Watcher struct {
	client     *textnow.Client
	interval   time.Duration
	webhookURL string
	webhookHC  *http.Client
	maxHistory int

	mu      sync.RWMutex
	cursor  int64
	recent  []InboundMessage
	subs    map[chan InboundMessage]struct{}
	running bool
}

// New creates a new inbound Watcher.
func New(client *textnow.Client, opts Options) *Watcher {
	interval := opts.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	maxHist := opts.MaxHistory
	if maxHist <= 0 {
		maxHist = 100
	}
	return &Watcher{
		client:     client,
		interval:   interval,
		webhookURL: opts.WebhookURL,
		webhookHC:  &http.Client{Timeout: 10 * time.Second},
		maxHistory: maxHist,
		subs:       make(map[chan InboundMessage]struct{}),
	}
}

// Start runs the continuous polling loop until ctx is canceled.
func (w *Watcher) Start(ctx context.Context) {
	w.mu.Lock()
	w.running = true
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.running = false
		w.mu.Unlock()
	}()

	// Seed initial cursor so we only report messages arriving after startup.
	if res, err := w.client.Receive(ctx, 0); err != nil {
		log.Printf("[watcher] initial cursor sync failed (will retry): %v", err)
	} else {
		w.mu.Lock()
		w.cursor = res.NextCursor
		w.mu.Unlock()
		log.Printf("[watcher] scanning for incoming SMS every %s (starting cursor=%d)", w.interval, res.NextCursor)
	}

	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.pollOnce(ctx)
		}
	}
}

func (w *Watcher) pollOnce(ctx context.Context) {
	w.mu.RLock()
	since := w.cursor
	w.mu.RUnlock()

	res, err := w.client.Receive(ctx, since)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[watcher] poll error: %v", err)
		}
		return
	}

	// If initial seed had failed (since == 0), just adopt the cursor without replaying old history.
	if since == 0 {
		w.mu.Lock()
		w.cursor = res.NextCursor
		w.mu.Unlock()
		log.Printf("[watcher] synced cursor=%d", res.NextCursor)
		return
	}

	if res.NextCursor > since {
		w.mu.Lock()
		w.cursor = res.NextCursor
		w.mu.Unlock()
	}

	for _, raw := range res.Messages {
		var m InboundMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		if m.MessageDirection != 1 {
			continue
		}
		m.Raw = raw
		w.dispatch(ctx, m)
	}
}

func (w *Watcher) dispatch(ctx context.Context, m InboundMessage) {
	log.Printf("[INBOUND SMS] id=%d from=%s msg=%q", m.ID, m.ContactValue, m.Message)

	w.mu.Lock()
	w.recent = append(w.recent, m)
	if len(w.recent) > w.maxHistory {
		w.recent = w.recent[len(w.recent)-w.maxHistory:]
	}
	subs := make([]chan InboundMessage, 0, len(w.subs))
	for ch := range w.subs {
		subs = append(subs, ch)
	}
	w.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- m:
		default:
			// Slow subscriber; drop rather than block the poller.
		}
	}

	if w.webhookURL != "" {
		go w.postWebhook(ctx, m)
	}
}

func (w *Watcher) postWebhook(ctx context.Context, m InboundMessage) {
	body, err := json.Marshal(m)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.webhookURL, bytes.NewReader(body))
	if err != nil {
		log.Printf("[watcher] webhook build error: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.webhookHC.Do(req)
	if err != nil {
		log.Printf("[watcher] webhook POST failed: %v", err)
		return
	}
	_ = resp.Body.Close()
}

// Subscribe returns a channel that receives new incoming messages and an unsubscribe func.
func (w *Watcher) Subscribe() (<-chan InboundMessage, func()) {
	ch := make(chan InboundMessage, 32)
	w.mu.Lock()
	w.subs[ch] = struct{}{}
	w.mu.Unlock()

	return ch, func() {
		w.mu.Lock()
		if _, ok := w.subs[ch]; ok {
			delete(w.subs, ch)
			close(ch)
		}
		w.mu.Unlock()
	}
}

// Recent returns a copy of recently detected incoming messages and the current cursor.
func (w *Watcher) Recent() ([]InboundMessage, int64, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make([]InboundMessage, len(w.recent))
	copy(out, w.recent)
	return out, w.cursor, w.running
}
