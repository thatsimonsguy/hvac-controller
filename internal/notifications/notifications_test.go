package notifications

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thatsimonsguy/hvac-controller/internal/model"
)

type received struct {
	path   string
	key    string
	ctype  string
	method string
	msg    gotifyMessage
}

type fakeGotify struct {
	mu     sync.Mutex
	reqs   []received
	status int
	srv    *httptest.Server
}

func newFakeGotify(t *testing.T, status int) *fakeGotify {
	f := &fakeGotify{status: status}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m gotifyMessage
		_ = json.NewDecoder(r.Body).Decode(&m)
		f.mu.Lock()
		f.reqs = append(f.reqs, received{path: r.URL.Path, key: r.Header.Get("X-Gotify-Key"), ctype: r.Header.Get("Content-Type"), method: r.Method, msg: m})
		st := f.status
		f.mu.Unlock()
		w.WriteHeader(st)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGotify) requests() []received {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]received(nil), f.reqs...)
}

func newTestSender(t *testing.T, url string, level Level, now func() time.Time) *Sender {
	s := NewSender(Options{URL: url, Token: "test-token", Level: level, Timeout: time.Second, Backoff: 5 * time.Millisecond, Now: now})
	t.Cleanup(s.Stop)
	return s
}

func TestSenderPostsGotifyMessage(t *testing.T) {
	f := newFakeGotify(t, http.StatusOK)
	s := newTestSender(t, f.srv.URL+"/", LevelCritical, nil) // trailing slash is tolerated

	assert.True(t, s.Notify(FailsafeStarted(model.ModeHeating, "Basement", 47.6)))
	require.True(t, s.Flush(2*time.Second))

	reqs := f.requests()
	require.Len(t, reqs, 1)
	r := reqs[0]
	assert.Equal(t, http.MethodPost, r.method)
	assert.Equal(t, "/message", r.path)
	assert.Equal(t, "test-token", r.key)
	assert.Equal(t, "application/json", r.ctype)
	assert.Equal(t, "HVAC: Freeze protection on", r.msg.Title)
	assert.Equal(t, "Basement has dropped to 48°F, so freeze protection has taken over and is forcing the heat on. Your normal settings are on hold until it ends.", r.msg.Message)
	assert.Equal(t, 8, r.msg.Priority)
}

func TestSenderPriorities(t *testing.T) {
	f := newFakeGotify(t, http.StatusOK)
	s := newTestSender(t, f.srv.URL, LevelInfo, nil)

	s.Notify(Event{Key: "a", Class: ClassCritical, Title: "HVAC: a", Message: "a"})
	s.Notify(Event{Key: "a.resolved", Class: ClassResolved, Title: "HVAC: b", Message: "b", Resolves: "a"})
	s.Notify(Event{Key: "c", Class: ClassInfo, Title: "HVAC: c", Message: "c"})
	require.True(t, s.Flush(2*time.Second))

	reqs := f.requests()
	require.Len(t, reqs, 3)
	assert.Equal(t, []int{8, 5, 3}, []int{reqs[0].msg.Priority, reqs[1].msg.Priority, reqs[2].msg.Priority})
}

func TestSenderDisabledWhenUnconfigured(t *testing.T) {
	f := newFakeGotify(t, http.StatusOK)
	for _, o := range []Options{
		{URL: "", Token: "tok"},
		{URL: f.srv.URL, Token: ""},
		{},
	} {
		s := NewSender(o)
		assert.False(t, s.Enabled())
		assert.False(t, s.Notify(FailsafeStarted(model.ModeCooling, "Main Floor", 91)))
		assert.True(t, s.Flush(10*time.Millisecond))
	}
	assert.Empty(t, f.requests())
}

func TestInitWithoutTokenDisables(t *testing.T) {
	restore := SetNotifier(NewSender(Options{}))
	defer restore()
	Init("https://gotify.invalid", "", LevelCritical)
	assert.False(t, Notify(UnexpectedRestart()))
	assert.True(t, Flush(10*time.Millisecond))
}

func TestSenderLevelFiltering(t *testing.T) {
	f := newFakeGotify(t, http.StatusOK)
	critical := newTestSender(t, f.srv.URL, LevelCritical, nil)
	assert.False(t, critical.Notify(ControllerStarted()), "info events are off at critical level")
	assert.True(t, critical.Notify(UnexpectedRestart()))
	require.True(t, critical.Flush(2*time.Second))
	reqs := f.requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, "HVAC: Controller restarted unexpectedly", reqs[0].msg.Title)

	info := newTestSender(t, f.srv.URL, LevelInfo, nil)
	assert.True(t, info.Notify(ControllerStarted()))
	require.True(t, info.Flush(2*time.Second))
	assert.Len(t, f.requests(), 2)

	// Default level (unset) is critical.
	def := newTestSender(t, f.srv.URL, "", nil)
	assert.False(t, def.Notify(ControllerStarted()))
}

func TestSenderCooldownAndResolvedPairing(t *testing.T) {
	f := newFakeGotify(t, http.StatusOK)
	now := time.Date(2026, 1, 10, 6, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	s := newTestSender(t, f.srv.URL, LevelCritical, clock)

	assert.True(t, s.Notify(BoilerStarted(70)))
	now = now.Add(5 * time.Hour)
	assert.False(t, s.Notify(BoilerStarted(68)), "second boiler start within 6h is suppressed")
	now = now.Add(61 * time.Minute)
	assert.True(t, s.Notify(BoilerStarted(69)), "allowed again after 6h")

	// Cooldown is per key: a different key is unaffected.
	assert.True(t, s.Notify(SensorFailed("basement", "Basement", 67)))

	// Resolved pairs with the alert it follows up.
	assert.True(t, s.Notify(SensorRecovered("basement", "Basement", 68)))
	assert.False(t, s.Notify(SensorRecovered("basement", "Basement", 68)), "already resolved")
	now = now.Add(10 * time.Minute)
	assert.False(t, s.Notify(SensorFailed("basement", "Basement", 67)), "flapping sensor within the hour is suppressed")
	assert.False(t, s.Notify(SensorRecovered("basement", "Basement", 68)), "so is its recovery")
	assert.False(t, s.Notify(ZoneLagResolved("garage", "Garage", 52, 55, 3)), "no resolve without an alert")

	require.True(t, s.Flush(2*time.Second))
	assert.Len(t, f.requests(), 4)
}

func TestSenderRetriesThenSucceeds(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	s := newTestSender(t, srv.URL, LevelCritical, nil)
	s.Notify(UnexpectedRestart())
	require.True(t, s.Flush(2*time.Second))
	mu.Lock()
	assert.Equal(t, 3, calls)
	mu.Unlock()
}

func TestSenderDoesNotRetryAuthFailure(t *testing.T) {
	f := newFakeGotify(t, http.StatusUnauthorized)
	s := newTestSender(t, f.srv.URL, LevelCritical, nil)
	s.Notify(UnexpectedRestart())
	require.True(t, s.Flush(2*time.Second))
	assert.Len(t, f.requests(), 1)
}

func TestSenderGivesUpAfterAttempts(t *testing.T) {
	f := newFakeGotify(t, http.StatusInternalServerError)
	s := newTestSender(t, f.srv.URL, LevelCritical, nil)
	s.Notify(UnexpectedRestart())
	require.True(t, s.Flush(2*time.Second))
	assert.Len(t, f.requests(), 4)
}

// A hung Gotify server must never slow the caller: Notify returns at once, and once the bounded
// queue is full further events are dropped rather than waited on.
func TestSenderNonBlockingWhenServerHangs(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	s := NewSender(Options{URL: srv.URL, Token: "t", Timeout: 5 * time.Second, QueueSize: 4, Attempts: 1})
	defer s.Stop()

	start := time.Now()
	accepted := 0
	for i := 0; i < 50; i++ {
		if s.Notify(Event{Key: "k" + string(rune('a'+i)), Class: ClassCritical, Title: "HVAC: t", Message: "m"}) {
			accepted++
		}
	}
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 100*time.Millisecond, "Notify must not wait on the network")
	assert.LessOrEqual(t, accepted, 5, "queue (4) plus at most one in flight")
	assert.GreaterOrEqual(t, accepted, 4)
	assert.False(t, s.Flush(50*time.Millisecond), "flush is bounded by its timeout")
}

func TestMessageTexts(t *testing.T) {
	cases := []struct {
		ev         Event
		title, msg string
		class      Class
	}{
		{FailsafeStarted(model.ModeCooling, "Main Floor", 90.6), "HVAC: Overheat protection on",
			"Main Floor has climbed to 91°F, so overheat protection has taken over and is forcing the cooling on. Your normal settings are on hold until it ends.", ClassCritical},
		{FailsafeEnded(model.ModeHeating, model.ModeHeating), "HVAC: Freeze protection off",
			"All rooms are back in a safe range. The system has gone back to heating mode.", ClassResolved},
		{FailsafeEnded(model.ModeCooling, model.ModeOff), "HVAC: Overheat protection off",
			"All rooms are back in a safe range. The system has gone back to off, as it was set before.", ClassResolved},
		{BoilerStarted(74.4), "HVAC: Backup boiler turned on",
			"The heat pumps are down or not keeping up, so the backup boiler has started. The buffer tank is at 74°F. Worth checking the heat pumps.", ClassCritical},
		{ZoneLagging("basement", "Basement", model.ModeHeating, 65.2, 70, 3, 90*time.Minute), "HVAC: Basement not warming up",
			"Basement has been at least 3°F below its 70°F set point for 90 minutes and is not warming up (now 65°F). The heating may need attention.", ClassCritical},
		{ZoneLagging("main_floor", "Main Floor", model.ModeCooling, 77, 72, 2.5, 120*time.Minute), "HVAC: Main Floor not cooling down",
			"Main Floor has been at least 2.5°F above its 72°F set point for 120 minutes and is not cooling down (now 77°F). The cooling may need attention.", ClassCritical},
		{ZoneLagResolved("basement", "Basement", 68, 70, 3), "HVAC: Basement back on track",
			"Basement is now 68°F, within 3°F of its 70°F set point.", ClassResolved},
		{PinsCorrected(3), "HVAC: Relays reset at startup",
			"When the controller started, 3 relays were in the wrong position and have been set back to where they belong.", ClassInfo},
		{SystemModeDeferred(model.ModeCooling, model.ModeHeating), "HVAC: Mode change on hold",
			"The system was asked to switch to cooling mode, but freeze protection is running. It will do so once that ends.", ClassInfo},
		{PinsCorrected(1), "HVAC: Relays reset at startup",
			"When the controller started, 1 relay was in the wrong position and has been set back to where it belongs.", ClassInfo},
		{DeviceMaintenance("heat_pump_A", true), "HVAC: Heat pump A in maintenance",
			"Heat pump A has been taken out of service and will stay off until maintenance mode is turned off.", ClassInfo},
		{DeviceMaintenance("boiler", false), "HVAC: Boiler back in service",
			"Boiler has been returned to service and will run normally again.", ClassInfo},
		{SystemModeChanged(model.ModeCirculate), "HVAC: System set to fan-only",
			"The system has been switched to fan-only mode.", ClassInfo},
		{SystemModeDeferred(model.ModeOff, model.ModeHeating), "HVAC: Mode change on hold",
			"The system was asked to turn off, but freeze protection is running. It will do so once that ends.", ClassInfo},
	}
	for _, c := range cases {
		assert.Equal(t, c.title, c.ev.Title)
		assert.Equal(t, c.msg, c.ev.Message)
		assert.Equal(t, c.class, c.ev.Class, c.title)
	}
}
