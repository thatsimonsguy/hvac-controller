package db

import (
	"database/sql"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thatsimonsguy/hvac-controller/internal/model"
)

func setupSystemModeDB(t *testing.T, mode model.SystemMode) *sql.DB {
	t.Helper()
	d, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	d.SetMaxOpenConns(1) // keep every query on the same in-memory database
	t.Cleanup(func() { d.Close() })
	_, err = d.Exec(`CREATE TABLE system (
		id INTEGER PRIMARY KEY CHECK(id=1),
		system_mode TEXT NOT NULL,
		override_active BOOLEAN DEFAULT FALSE,
		prior_system_mode TEXT DEFAULT NULL
	)`)
	require.NoError(t, err)
	_, err = d.Exec(`INSERT INTO system (id, system_mode, override_active, prior_system_mode) VALUES (1, ?, FALSE, NULL)`, string(mode))
	require.NoError(t, err)
	return d
}

func requireState(t *testing.T, d *sql.DB, mode model.SystemMode, override bool, pending model.SystemMode) {
	t.Helper()
	state, err := GetSystemModeState(d)
	require.NoError(t, err)
	assert.Equal(t, SystemModeState{Mode: mode, OverrideActive: override, PendingMode: pending}, state)
}

func TestRequestSystemModeNoOverride(t *testing.T) {
	d := setupSystemModeDB(t, model.ModeOff)
	deferred, err := RequestSystemMode(d, model.ModeCooling)
	require.NoError(t, err)
	assert.False(t, deferred)
	requireState(t, d, model.ModeCooling, false, "")

	var prior sql.NullString
	require.NoError(t, d.QueryRow(`SELECT prior_system_mode FROM system WHERE id = 1`).Scan(&prior))
	assert.False(t, prior.Valid, "prior_system_mode must stay untouched without an override")
}

func TestRequestSystemModeDuringOverride(t *testing.T) {
	tests := []struct {
		name         string
		startMode    model.SystemMode
		overrideMode model.SystemMode
		requested    []model.SystemMode
	}{
		{"freeze protection (heating override)", model.ModeOff, model.ModeHeating, []model.SystemMode{model.ModeOff}},
		{"freeze protection, request cooling", model.ModeCooling, model.ModeHeating, []model.SystemMode{model.ModeCirculate}},
		{"overheat protection (cooling override)", model.ModeHeating, model.ModeCooling, []model.SystemMode{model.ModeOff}},
		{"overheat protection, request heating", model.ModeOff, model.ModeCooling, []model.SystemMode{model.ModeHeating}},
		{"heating override, requested twice keeps last", model.ModeOff, model.ModeHeating, []model.SystemMode{model.ModeCooling, model.ModeCirculate}},
		{"cooling override, requested twice keeps last", model.ModeOff, model.ModeCooling, []model.SystemMode{model.ModeHeating, model.ModeOff}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := setupSystemModeDB(t, tt.startMode)
			require.NoError(t, SetSystemOverride(d, tt.overrideMode))
			requireState(t, d, tt.overrideMode, true, tt.startMode)

			for _, m := range tt.requested {
				deferred, err := RequestSystemMode(d, m)
				require.NoError(t, err)
				assert.True(t, deferred)
				// Live mode stays the override mode; request becomes the pending mode.
				requireState(t, d, tt.overrideMode, true, m)
			}

			last := tt.requested[len(tt.requested)-1]
			require.NoError(t, ClearSystemOverride(d))
			requireState(t, d, last, false, "")

			// After the override ends, requests apply immediately again.
			deferred, err := RequestSystemMode(d, tt.overrideMode)
			require.NoError(t, err)
			assert.False(t, deferred)
			requireState(t, d, tt.overrideMode, false, "")
		})
	}
}

func TestGetSystemModeStatePendingDefaultsToOff(t *testing.T) {
	d := setupSystemModeDB(t, model.ModeHeating)
	_, err := d.Exec(`UPDATE system SET override_active = TRUE, prior_system_mode = NULL WHERE id = 1`)
	require.NoError(t, err)
	// ClearSystemOverride restores "off" when no prior mode is stored; pending_mode reports the same.
	requireState(t, d, model.ModeHeating, true, model.ModeOff)
}
