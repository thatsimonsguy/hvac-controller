// Package runstate records whether the controller's previous run ended cleanly, so a start after a
// crash can be reported - at most once per hour, so a crash loop does not send a message every few
// seconds.
package runstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// FileName is the state file kept in the config's state_file_path directory (data/ by default).
const FileName = "controller_run_state.json"

// AlertInterval is the minimum time between two unexpected-restart notifications.
const AlertInterval = time.Hour

// State is what is persisted between runs.
type State struct {
	// Running is true from startup until a clean shutdown; finding it true at startup means the
	// previous run did not end cleanly.
	Running   bool      `json:"running"`
	StartedAt time.Time `json:"started_at"`
	StoppedAt time.Time `json:"stopped_at,omitempty"`
	// LastUnexpectedAlert is when the last unexpected-restart notification was sent.
	LastUnexpectedAlert time.Time `json:"last_unexpected_alert,omitempty"`
}

// StartKind classifies a startup.
type StartKind int

const (
	// FirstStart: no state file existed (first ever start, or the file was unreadable).
	FirstStart StartKind = iota
	// CleanStart: the previous run shut down cleanly.
	CleanStart
	// UnexpectedStart: the previous run did not shut down cleanly.
	UnexpectedStart
)

func (k StartKind) String() string {
	switch k {
	case FirstStart:
		return "first"
	case CleanStart:
		return "clean"
	case UnexpectedStart:
		return "unexpected"
	}
	return "unknown"
}

// Decide is the pure startup decision. prev is nil when there is no usable previous state. It
// returns the kind of start, whether to send the unexpected-restart notification, and the state to
// persist for this run.
func Decide(prev *State, now time.Time) (StartKind, bool, State) {
	next := State{Running: true, StartedAt: now}
	if prev == nil {
		return FirstStart, false, next
	}
	next.LastUnexpectedAlert = prev.LastUnexpectedAlert
	if !prev.Running {
		return CleanStart, false, next
	}
	alert := prev.LastUnexpectedAlert.IsZero() || now.Sub(prev.LastUnexpectedAlert) >= AlertInterval ||
		now.Before(prev.LastUnexpectedAlert) // clock went backwards: do not stay silent forever
	if alert {
		next.LastUnexpectedAlert = now
	}
	return UnexpectedStart, alert, next
}

// Path returns the state file path inside dir ("data/" when dir is empty).
func Path(dir string) string {
	if dir == "" {
		dir = "data"
	}
	return filepath.Join(dir, FileName)
}

// Load reads the state file. It returns (nil, nil) when the file does not exist.
func Load(path string) (*State, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &st, nil
}

// Save writes the state atomically (temp file + rename).
func Save(path string, st State) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Startup loads the previous state, decides, and persists this run as running. A corrupt or
// unreadable state file is treated as no state (no alert) and reported through loadErr.
func Startup(path string, now time.Time) (kind StartKind, alert bool, loadErr error, saveErr error) {
	prev, loadErr := Load(path)
	if loadErr != nil {
		prev = nil
	}
	kind, alert, next := Decide(prev, now)
	saveErr = Save(path, next)
	return kind, alert, loadErr, saveErr
}

// MarkCleanExit records that this run is ending cleanly.
func MarkCleanExit(path string, now time.Time) error {
	prev, err := Load(path)
	st := State{}
	if err == nil && prev != nil {
		st = *prev
	}
	st.Running = false
	st.StoppedAt = now
	return Save(path, st)
}
