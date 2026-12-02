package failsafecontroller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thatsimonsguy/hvac-controller/db"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
	"github.com/thatsimonsguy/hvac-controller/internal/notifications"
)

func TestFailsafeNotifications(t *testing.T) {
	cases := []struct {
		name         string
		userMode     model.SystemMode
		temp         float64
		overrideMode model.SystemMode
		startTitle   string
		startMessage string
		endTitle     string
		endMessage   string
	}{
		{
			name: "freeze protection", userMode: model.ModeOff, temp: 47.6, overrideMode: model.ModeHeating,
			startTitle:   "HVAC: Freeze protection on",
			startMessage: "Basement has dropped to 48°F, so freeze protection has taken over and is forcing the heat on. Your normal settings are on hold until it ends.",
			endTitle:     "HVAC: Freeze protection off",
			endMessage:   "All rooms are back in a safe range. The system has gone back to off, as it was set before.",
		},
		{
			name: "overheat protection", userMode: model.ModeHeating, temp: 91.2, overrideMode: model.ModeCooling,
			startTitle:   "HVAC: Overheat protection on",
			startMessage: "Basement has climbed to 91°F, so overheat protection has taken over and is forcing the cooling on. Your normal settings are on hold until it ends.",
			endTitle:     "HVAC: Overheat protection off",
			endMessage:   "All rooms are back in a safe range. The system has gone back to heating mode.",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dbConn := setupFailsafeTestDB(t)
			defer dbConn.Close()
			dbConn.SetMaxOpenConns(1)
			_, err := dbConn.Exec(`INSERT INTO system (id, system_mode) VALUES (1, ?)`, string(c.userMode))
			require.NoError(t, err)

			rec := &notifications.Recorder{}
			defer notifications.SetNotifier(rec)()

			states := []ZoneState{{Zone: model.Zone{ID: "basement", Label: "Basement"}, Temperature: c.temp}}

			// Start: the override is set and one critical notification goes out.
			action := evaluateFailsafeActions(states, false, 50, 90, 5)
			require.True(t, action.SetOverride)
			executeFailsafeActions(dbConn, action)
			active, err := db.GetSystemOverride(dbConn)
			require.NoError(t, err)
			assert.True(t, active)

			evs := rec.Events()
			require.Len(t, evs, 1)
			assert.Equal(t, notifications.ClassCritical, evs[0].Class)
			assert.Equal(t, c.startTitle, evs[0].Title)
			assert.Equal(t, c.startMessage, evs[0].Message)

			// Still unsafe: nothing more.
			executeFailsafeActions(dbConn, evaluateFailsafeActions(states, true, 50, 90, 5))
			assert.Len(t, rec.Events(), 1)

			// End: back in range, override cleared, resolved follow-up names the restored mode.
			states[0].Temperature = 70
			action = evaluateFailsafeActions(states, true, 50, 90, 5)
			require.True(t, action.ClearOverride)
			executeFailsafeActions(dbConn, action)
			mode, err := db.GetSystemMode(dbConn)
			require.NoError(t, err)
			assert.Equal(t, c.userMode, mode, "control behaviour unchanged: prior mode restored")

			evs = rec.Events()
			require.Len(t, evs, 2)
			assert.Equal(t, notifications.ClassResolved, evs[1].Class)
			assert.Equal(t, notifications.KeyFailsafe, evs[1].Resolves)
			assert.Equal(t, c.endTitle, evs[1].Title)
			assert.Equal(t, c.endMessage, evs[1].Message)
		})
	}
}

// A mode the user requested during the override is the one reported when it ends.
func TestFailsafeEndReportsDeferredMode(t *testing.T) {
	dbConn := setupFailsafeTestDB(t)
	defer dbConn.Close()
	dbConn.SetMaxOpenConns(1)
	_, err := dbConn.Exec(`INSERT INTO system (id, system_mode) VALUES (1, 'off')`)
	require.NoError(t, err)
	rec := &notifications.Recorder{}
	defer notifications.SetNotifier(rec)()

	states := []ZoneState{{Zone: model.Zone{ID: "basement", Label: "Basement"}, Temperature: 45}}
	executeFailsafeActions(dbConn, evaluateFailsafeActions(states, false, 50, 90, 5))
	_, err = db.RequestSystemMode(dbConn, model.ModeHeating)
	require.NoError(t, err)
	states[0].Temperature = 65
	executeFailsafeActions(dbConn, evaluateFailsafeActions(states, true, 50, 90, 5))

	evs := rec.Events()
	require.Len(t, evs, 2)
	assert.Equal(t, "All rooms are back in a safe range. The system has gone back to heating mode.", evs[1].Message)
}

func TestFailsafeLabelFallsBackToID(t *testing.T) {
	rec := &notifications.Recorder{}
	defer notifications.SetNotifier(rec)()
	notifyOverrideStarted(FailsafeAction{OverrideMode: model.ModeHeating, TriggerZone: "basement", TriggerTemp: 49})
	evs := rec.Events()
	require.Len(t, evs, 1)
	assert.Contains(t, evs[0].Message, "basement has dropped to 49°F")
}
