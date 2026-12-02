package runstate

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var t0 = time.Date(2026, 1, 10, 6, 0, 0, 0, time.UTC)

func TestDecide(t *testing.T) {
	kind, alert, next := Decide(nil, t0)
	assert.Equal(t, FirstStart, kind)
	assert.False(t, alert, "first ever start never alerts")
	assert.True(t, next.Running)

	kind, alert, next = Decide(&State{Running: false, LastUnexpectedAlert: t0.Add(-10 * time.Minute)}, t0)
	assert.Equal(t, CleanStart, kind)
	assert.False(t, alert)
	assert.Equal(t, t0.Add(-10*time.Minute), next.LastUnexpectedAlert, "alert time is carried forward")

	kind, alert, next = Decide(&State{Running: true}, t0)
	assert.Equal(t, UnexpectedStart, kind)
	assert.True(t, alert)
	assert.Equal(t, t0, next.LastUnexpectedAlert)

	kind, alert, next = Decide(&State{Running: true, LastUnexpectedAlert: t0.Add(-59 * time.Minute)}, t0)
	assert.Equal(t, UnexpectedStart, kind)
	assert.False(t, alert, "rate limited to one per hour")
	assert.Equal(t, t0.Add(-59*time.Minute), next.LastUnexpectedAlert)

	_, alert, _ = Decide(&State{Running: true, LastUnexpectedAlert: t0.Add(-time.Hour)}, t0)
	assert.True(t, alert, "allowed again after an hour")

	_, alert, _ = Decide(&State{Running: true, LastUnexpectedAlert: t0.Add(24 * time.Hour)}, t0)
	assert.True(t, alert, "a clock that went backwards does not silence alerts forever")
}

func TestStartupAndCleanExitCycle(t *testing.T) {
	path := Path(t.TempDir())

	kind, alert, loadErr, saveErr := Startup(path, t0)
	assert.Equal(t, FirstStart, kind)
	assert.False(t, alert)
	assert.NoError(t, loadErr)
	assert.NoError(t, saveErr)

	// Clean shutdown then start: clean, no alert.
	require.NoError(t, MarkCleanExit(path, t0.Add(time.Minute)))
	kind, alert, _, _ = Startup(path, t0.Add(2*time.Minute))
	assert.Equal(t, CleanStart, kind)
	assert.False(t, alert)

	// Crash (no marker) then start: alert.
	kind, alert, _, _ = Startup(path, t0.Add(3*time.Minute))
	assert.Equal(t, UnexpectedStart, kind)
	assert.True(t, alert)

	// Crash loop: restarts every 10 seconds for an hour send nothing more...
	at := t0.Add(3 * time.Minute)
	for i := 0; i < 359; i++ {
		at = at.Add(10 * time.Second)
		_, alert, _, _ = Startup(path, at)
		assert.False(t, alert, "restart %d", i)
	}
	// ...until the hour is up.
	_, alert, _, _ = Startup(path, t0.Add(3*time.Minute+time.Hour))
	assert.True(t, alert)

	// A clean exit in between does not reset the rate limit.
	require.NoError(t, MarkCleanExit(path, t0.Add(64*time.Minute)))
	_, alert, _, _ = Startup(path, t0.Add(65*time.Minute))
	assert.False(t, alert)
	_, alert, _, _ = Startup(path, t0.Add(66*time.Minute))
	assert.False(t, alert, "still within the hour of the last alert")
}

func TestStartupCreatesDirectory(t *testing.T) {
	path := Path(filepath.Join(t.TempDir(), "nested", "data"))
	_, _, _, saveErr := Startup(path, t0)
	assert.NoError(t, saveErr)
	_, err := os.Stat(path)
	assert.NoError(t, err)
}

func TestCorruptStateTreatedAsFirstStart(t *testing.T) {
	path := Path(t.TempDir())
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o644))
	kind, alert, loadErr, saveErr := Startup(path, t0)
	assert.Equal(t, FirstStart, kind)
	assert.False(t, alert)
	assert.Error(t, loadErr)
	assert.NoError(t, saveErr)
	// The file is rewritten, so the next crash is detected normally.
	kind, alert, loadErr, _ = Startup(path, t0.Add(time.Minute))
	assert.NoError(t, loadErr)
	assert.Equal(t, UnexpectedStart, kind)
	assert.True(t, alert)
}

func TestPathDefault(t *testing.T) {
	assert.Equal(t, filepath.Join("data", FileName), Path(""))
	assert.Equal(t, filepath.Join("data", FileName), Path("data/"))
}
