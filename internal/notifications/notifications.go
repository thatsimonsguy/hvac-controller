// Package notifications sends push notifications to the owner's Gotify server.
//
// Sending never blocks the caller: events are put on a small bounded queue that a single goroutine
// drains. Only critical events (and their "resolved" follow-ups) are sent by default; informational
// events are sent only when notify_level is "info". A per-key cooldown keeps a flapping condition
// from sending a stream of messages.
package notifications

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
)

// TokenEnvVar is the environment variable holding the Gotify application token. The token is never
// read from config.json and never logged.
const TokenEnvVar = "GOTIFY_TOKEN"

// Class says how important an event is.
type Class int

const (
	// ClassCritical events are always sent when notifications are enabled.
	ClassCritical Class = iota
	// ClassResolved events are the follow-up to a critical event; sent in the critical class.
	ClassResolved
	// ClassInfo events are sent only when notify_level is "info".
	ClassInfo
)

func (c Class) String() string {
	switch c {
	case ClassCritical:
		return "critical"
	case ClassResolved:
		return "resolved"
	case ClassInfo:
		return "info"
	default:
		return "unknown"
	}
}

// Gotify priorities per class.
const (
	PriorityCritical = 8
	PriorityResolved = 5
	PriorityInfo     = 3
)

// Priority returns the Gotify priority for the class.
func (c Class) Priority() int {
	switch c {
	case ClassCritical:
		return PriorityCritical
	case ClassResolved:
		return PriorityResolved
	default:
		return PriorityInfo
	}
}

// Level is the notify_level setting.
type Level string

const (
	LevelCritical Level = "critical"
	LevelInfo     Level = "info"
)

// Event is one notification.
type Event struct {
	// Key identifies the condition, e.g. "failsafe" or "sensor.basement". Cooldown is per key.
	Key     string
	Class   Class
	Title   string
	Message string
	// Cooldown is the minimum time between two sends of the same Key. Zero means no cooldown.
	Cooldown time.Duration
	// Resolves, for a ClassResolved event, is the Key of the critical event it follows up. The
	// follow-up is only sent if that critical event was actually sent and not yet resolved, so a
	// suppressed (cooled-down) alert never gets an orphan "resolved" message.
	Resolves string
}

// Notifier is anything that accepts events. Notify must never block.
type Notifier interface {
	Notify(ev Event) bool
}

// Options configures a Sender.
type Options struct {
	URL       string
	Token     string
	Level     Level
	Timeout   time.Duration // per HTTP attempt; default 10s
	QueueSize int           // default 16
	Attempts  int           // total attempts per message; default 4
	Backoff   time.Duration // first retry delay, doubled each retry; default 2s
	Now       func() time.Time
}

// Sender posts events to Gotify from a single background goroutine.
type Sender struct {
	endpoint string
	token    string
	level    Level
	enabled  bool
	client   *http.Client
	attempts int
	backoff  time.Duration
	now      func() time.Time

	queue   chan Event
	quit    chan struct{}
	pending int64 // events enqueued but not yet finished (sent or given up)

	mu       sync.Mutex
	lastSent map[string]time.Time
	open     map[string]bool // critical keys sent and not yet resolved
}

// NewSender builds a sender. With an empty URL or token it is disabled: Notify only logs.
func NewSender(o Options) *Sender {
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Second
	}
	if o.QueueSize <= 0 {
		o.QueueSize = 16
	}
	if o.Attempts <= 0 {
		o.Attempts = 4
	}
	if o.Backoff <= 0 {
		o.Backoff = 2 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Level == "" {
		o.Level = LevelCritical
	}

	s := &Sender{
		endpoint: strings.TrimRight(o.URL, "/") + "/message",
		token:    o.Token,
		level:    o.Level,
		enabled:  o.URL != "" && o.Token != "",
		client:   &http.Client{Timeout: o.Timeout},
		attempts: o.Attempts,
		backoff:  o.Backoff,
		now:      o.Now,
		queue:    make(chan Event, o.QueueSize),
		quit:     make(chan struct{}),
		lastSent: make(map[string]time.Time),
		open:     make(map[string]bool),
	}
	if s.enabled {
		go s.run()
	}
	return s
}

// Enabled reports whether the sender will actually post messages.
func (s *Sender) Enabled() bool { return s.enabled }

// Notify filters and enqueues an event. It never blocks; it returns true if the event was queued.
func (s *Sender) Notify(ev Event) bool {
	logEv := log.With().Str("key", ev.Key).Str("class", ev.Class.String()).Str("title", ev.Title).Logger()

	if ev.Class == ClassInfo && s.level != LevelInfo {
		logEv.Debug().Msg("Notification skipped: info events are off (notify_level is critical)")
		return false
	}
	if !s.enabled {
		logEv.Info().Str("message", ev.Message).Msg("Notification not sent: notifications are disabled")
		return false
	}

	s.mu.Lock()
	now := s.now()
	if ev.Class == ClassResolved {
		if ev.Resolves != "" && !s.open[ev.Resolves] {
			s.mu.Unlock()
			logEv.Info().Str("resolves", ev.Resolves).Msg("Notification skipped: the alert it resolves was never sent")
			return false
		}
	} else if ev.Cooldown > 0 {
		if last, ok := s.lastSent[ev.Key]; ok && now.Sub(last) < ev.Cooldown {
			s.mu.Unlock()
			logEv.Info().Dur("cooldown", ev.Cooldown).Time("last_sent", last).Msg("Notification skipped: still in cooldown")
			return false
		}
	}

	atomic.AddInt64(&s.pending, 1)
	select {
	case s.queue <- ev:
	default:
		atomic.AddInt64(&s.pending, -1)
		s.mu.Unlock()
		logEv.Error().Msg("Notification dropped: send queue is full")
		return false
	}

	switch ev.Class {
	case ClassResolved:
		delete(s.open, ev.Resolves)
	case ClassCritical:
		s.open[ev.Key] = true
		s.lastSent[ev.Key] = now
	default:
		s.lastSent[ev.Key] = now
	}
	s.mu.Unlock()

	logEv.Debug().Msg("Notification queued")
	return true
}

// Flush waits until every queued event has been sent or given up on, or the timeout passes.
// It returns true if the queue drained.
func (s *Sender) Flush(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for atomic.LoadInt64(&s.pending) > 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// Stop ends the background goroutine (used by tests). Queued events are abandoned.
func (s *Sender) Stop() {
	select {
	case <-s.quit:
	default:
		close(s.quit)
	}
}

func (s *Sender) run() {
	for {
		select {
		case <-s.quit:
			return
		case ev := <-s.queue:
			s.deliver(ev)
			atomic.AddInt64(&s.pending, -1)
		}
	}
}

type gotifyMessage struct {
	Title    string `json:"title"`
	Message  string `json:"message"`
	Priority int    `json:"priority"`
}

// deliver posts one event, retrying transient failures with exponential backoff. Every outcome is
// logged; the token never is.
func (s *Sender) deliver(ev Event) {
	body, err := json.Marshal(gotifyMessage{Title: ev.Title, Message: ev.Message, Priority: ev.Class.Priority()})
	if err != nil {
		log.Error().Err(err).Str("key", ev.Key).Msg("Notification not sent: could not encode message")
		return
	}

	delay := s.backoff
	for attempt := 1; attempt <= s.attempts; attempt++ {
		status, err := s.post(body)
		if err == nil && status >= 200 && status < 300 {
			log.Info().Str("key", ev.Key).Str("title", ev.Title).Int("priority", ev.Class.Priority()).
				Int("status", status).Int("attempt", attempt).Msg("Notification sent")
			return
		}

		retryable := err != nil || status >= 500 || status == http.StatusTooManyRequests
		l := log.Warn().Str("key", ev.Key).Str("title", ev.Title).Int("attempt", attempt).Int("status", status)
		if err != nil {
			l = l.Err(err)
		}
		if !retryable {
			l.Msg("Notification rejected by Gotify (check gotify_url and GOTIFY_TOKEN); not retrying")
			break
		}
		if attempt == s.attempts {
			l.Msg("Notification attempt failed")
			break
		}
		l.Dur("retry_in", delay).Msg("Notification attempt failed; retrying")
		select {
		case <-time.After(delay):
		case <-s.quit:
			return
		}
		delay *= 2
	}
	log.Error().Str("key", ev.Key).Str("title", ev.Title).Msg("Notification not sent: giving up")
}

func (s *Sender) post(body []byte) (int, error) {
	req, err := http.NewRequest(http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gotify-Key", s.token)
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

// ---- process-wide notifier ----

var (
	currentMu sync.RWMutex
	current   Notifier = NewSender(Options{}) // disabled until Init
)

// Init configures the process-wide sender. A missing URL or token logs one warning and leaves
// notifications disabled; nothing else is affected.
func Init(url, token string, level Level) {
	s := NewSender(Options{URL: url, Token: token, Level: level})
	if !s.Enabled() {
		var missing []string
		if url == "" {
			missing = append(missing, "gotify_url (config.json)")
		}
		if token == "" {
			missing = append(missing, TokenEnvVar+" (environment)")
		}
		log.Warn().Strs("missing", missing).Msg("Gotify not configured - notifications disabled")
	} else {
		log.Info().Str("gotify_url", url).Str("notify_level", string(s.level)).Msg("Gotify notifications enabled")
	}
	set(s)
}

func set(n Notifier) Notifier {
	currentMu.Lock()
	defer currentMu.Unlock()
	prev := current
	current = n
	return prev
}

// SetNotifier replaces the process-wide notifier and returns a function that restores the previous
// one. Intended for tests.
func SetNotifier(n Notifier) (restore func()) {
	prev := set(n)
	return func() { set(prev) }
}

// Notify hands an event to the process-wide notifier. It never blocks.
func Notify(ev Event) bool {
	currentMu.RLock()
	n := current
	currentMu.RUnlock()
	return n.Notify(ev)
}

// Flush waits up to timeout for queued notifications to go out (used before exiting).
func Flush(timeout time.Duration) bool {
	currentMu.RLock()
	n := current
	currentMu.RUnlock()
	if f, ok := n.(interface{ Flush(time.Duration) bool }); ok {
		return f.Flush(timeout)
	}
	return true
}

// Recorder is a Notifier that records events; for tests in other packages.
type Recorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *Recorder) Notify(ev Event) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return true
}

// Events returns a copy of the recorded events.
func (r *Recorder) Events() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.events...)
}
