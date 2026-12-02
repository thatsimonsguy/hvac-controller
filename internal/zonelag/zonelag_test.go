package zonelag

import (
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thatsimonsguy/hvac-controller/internal/model"
	"github.com/thatsimonsguy/hvac-controller/internal/notifications"
)

var params = Params{Margin: 3, Window: 90 * time.Minute, MinProgress: 0.5}

var t0 = time.Date(2026, 1, 10, 6, 0, 0, 0, time.UTC)

func heatIn(minute int, temp float64) Input {
	return Input{
		Now: t0.Add(time.Duration(minute) * time.Minute), ZoneMode: model.ModeHeating, SystemMode: model.ModeHeating,
		Setpoint: 70, Temp: temp, TempValid: true,
	}
}

// run feeds inputs in order and returns the actions produced, in order, with their minute.
func run(t *testing.T, st State, ins []Input) (State, []Action) {
	t.Helper()
	var acts []Action
	for _, in := range ins {
		var a Action
		st, a = Evaluate(st, in, params)
		acts = append(acts, a)
	}
	return st, acts
}

// every returns one heating input per 5 minutes from start to end (inclusive) at a fixed temp.
func every(start, end int, temp float64) []Input {
	var ins []Input
	for m := start; m <= end; m += 5 {
		ins = append(ins, heatIn(m, temp))
	}
	return ins
}

func countActions(acts []Action, want Action) int {
	n := 0
	for _, a := range acts {
		if a == want {
			n++
		}
	}
	return n
}

func TestAlertsAfterWindowWhenNotWarming(t *testing.T) {
	st, acts := run(t, State{}, every(0, 85, 66))
	assert.Zero(t, countActions(acts, Alert), "not before 90 minutes")
	st, a := Evaluate(st, heatIn(90, 66), params)
	assert.Equal(t, Alert, a)
	assert.True(t, st.Alerted)

	// Sent once: still lagging, no repeat.
	_, acts = run(t, st, every(95, 300, 66))
	assert.Zero(t, countActions(acts, Alert))
}

func TestExactlyAtMarginCountsAsLagging(t *testing.T) {
	_, acts := run(t, State{}, every(0, 90, 67)) // 70 - 67 = 3 = margin
	assert.Equal(t, 1, countActions(acts, Alert))
}

func TestJustInsideMarginNeverAlerts(t *testing.T) {
	_, acts := run(t, State{}, every(0, 300, 67.1))
	assert.Zero(t, countActions(acts, Alert))
}

func TestWarmingByHalfDegreeSuppresses(t *testing.T) {
	// Rises exactly 0.5 over the 90 minutes: that counts as warming.
	ins := every(0, 85, 65)
	ins = append(ins, heatIn(90, 65.5))
	_, acts := run(t, State{}, ins)
	assert.Zero(t, countActions(acts, Alert))

	// Rises only 0.4: not warming.
	ins = every(0, 85, 65)
	ins = append(ins, heatIn(90, 65.4))
	_, acts = run(t, State{}, ins)
	assert.Equal(t, 1, countActions(acts, Alert))
}

func TestTrailingWindowUsedAfterSlowStart(t *testing.T) {
	// Warms 60 -> 62 over the first 90 minutes (no alert), then stalls at 62. The trailing window's
	// reference point is the reading 90 minutes back; it first falls below 61.5 (62 - 0.5) at the
	// minute-70 reading (61.56), so the alert comes at minute 160 and not before.
	var ins []Input
	for m := 0; m <= 90; m += 5 {
		ins = append(ins, heatIn(m, 60+2*float64(m)/90))
	}
	st, acts := run(t, State{}, ins)
	assert.Zero(t, countActions(acts, Alert))
	st, acts = run(t, st, every(95, 155, 62))
	assert.Zero(t, countActions(acts, Alert), "trailing window still includes the climb")
	_, a := Evaluate(st, heatIn(160, 62), params)
	assert.Equal(t, Alert, a)
}

func TestDippingInsideMarginResetsTimer(t *testing.T) {
	ins := every(0, 60, 66)
	ins = append(ins, heatIn(65, 67.5)) // back within margin briefly
	ins = append(ins, every(70, 150, 66)...)
	_, acts := run(t, State{}, ins)
	assert.Zero(t, countActions(acts, Alert), "only 80 continuous minutes after the dip")
	_, acts = run(t, State{}, append(ins, heatIn(160, 66)))
	assert.Equal(t, 1, countActions(acts, Alert))
}

func TestResetConditions(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Input)
	}{
		{"set point changed", func(in *Input) { in.Setpoint = 71 }},
		{"zone mode changed", func(in *Input) { in.ZoneMode = model.ModeOff }},
		{"system mode changed", func(in *Input) { in.SystemMode = model.ModeCirculate }},
		{"override active", func(in *Input) { in.OverrideActive = true }},
		{"invalid reading", func(in *Input) { in.TempValid = false }},
		{"maintenance", func(in *Input) { in.Maintenance = true }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ins := every(0, 60, 66)
			blip := heatIn(65, 66)
			c.mutate(&blip)
			ins = append(ins, blip)
			ins = append(ins, every(70, 150, 66)...) // 80 min after the reset
			st, acts := run(t, State{}, ins)
			assert.Zero(t, countActions(acts, Alert), "timer must have restarted")
			_, a := Evaluate(st, heatIn(160, 66), params)
			assert.Equal(t, Alert, a, "alerts 90 minutes after the reset")
		})
	}
}

func TestNotEligible(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Input)
	}{
		{"zone heating, system cooling", func(in *Input) { in.SystemMode = model.ModeCooling }},
		{"zone heating, system off", func(in *Input) { in.SystemMode = model.ModeOff }},
		{"zone off", func(in *Input) { in.ZoneMode = model.ModeOff; in.SystemMode = model.ModeOff }},
		{"zone circulate", func(in *Input) { in.ZoneMode = model.ModeCirculate; in.SystemMode = model.ModeCirculate }},
		{"override the whole time", func(in *Input) { in.OverrideActive = true }},
		{"maintenance the whole time", func(in *Input) { in.Maintenance = true }},
		{"invalid the whole time", func(in *Input) { in.TempValid = false }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var ins []Input
			for _, in := range every(0, 300, 60) {
				c.mutate(&in)
				ins = append(ins, in)
			}
			_, acts := run(t, State{}, ins)
			assert.Zero(t, countActions(acts, Alert))
		})
	}
}

func TestResolveAndRearm(t *testing.T) {
	st, acts := run(t, State{}, every(0, 90, 66))
	require.Equal(t, 1, countActions(acts, Alert))

	// Still 3 below: nothing.
	st, a := Evaluate(st, heatIn(95, 67), params)
	assert.Equal(t, None, a)
	// Back within margin: resolved, re-armed.
	st, a = Evaluate(st, heatIn(100, 67.2), params)
	assert.Equal(t, Resolve, a)
	assert.False(t, st.Alerted)
	// Only one resolve.
	st, a = Evaluate(st, heatIn(105, 68), params)
	assert.Equal(t, None, a)

	// Lags again: fresh 90-minute timer, then a new alert.
	st, acts = run(t, st, every(110, 195, 66))
	assert.Zero(t, countActions(acts, Alert))
	_, a = Evaluate(st, heatIn(200, 66), params)
	assert.Equal(t, Alert, a)
}

func TestInvalidReadingDoesNotResolve(t *testing.T) {
	st, _ := run(t, State{}, every(0, 90, 66))
	require.True(t, st.Alerted)
	in := heatIn(95, 0)
	in.TempValid = false
	st, a := Evaluate(st, in, params)
	assert.Equal(t, None, a)
	assert.True(t, st.Alerted)
}

func TestOverrideDoesNotResolveOrRealert(t *testing.T) {
	st, _ := run(t, State{}, every(0, 90, 66))
	require.True(t, st.Alerted)
	in := heatIn(95, 66)
	in.OverrideActive = true
	st, a := Evaluate(st, in, params)
	assert.Equal(t, None, a)
	assert.True(t, st.Alerted, "still alerted; nothing sent")
}

func TestSetpointLoweredResolves(t *testing.T) {
	st, _ := run(t, State{}, every(0, 90, 66))
	require.True(t, st.Alerted)
	in := heatIn(95, 66)
	in.Setpoint = 68 // now within 3
	st, a := Evaluate(st, in, params)
	assert.Equal(t, Resolve, a)
	assert.False(t, st.Alerted)
}

func TestModeChangeRearmsSilently(t *testing.T) {
	st, _ := run(t, State{}, every(0, 90, 66))
	require.True(t, st.Alerted)
	in := heatIn(95, 66)
	in.ZoneMode = model.ModeOff
	st, a := Evaluate(st, in, params)
	assert.Equal(t, None, a)
	assert.False(t, st.Alerted)
}

func TestCoolingMirror(t *testing.T) {
	cool := func(minute int, temp float64) Input {
		return Input{Now: t0.Add(time.Duration(minute) * time.Minute), ZoneMode: model.ModeCooling, SystemMode: model.ModeCooling,
			Setpoint: 72, Temp: temp, TempValid: true}
	}
	var st State
	var a Action
	alerts := 0
	for m := 0; m <= 90; m += 5 {
		st, a = Evaluate(st, cool(m, 76), params)
		if a == Alert {
			alerts++
		}
	}
	assert.Equal(t, 1, alerts)
	assert.Equal(t, model.ModeCooling, st.AlertMode)

	// Falling by 0.5 over the window suppresses.
	st = State{}
	alerts = 0
	for m := 0; m <= 90; m += 5 {
		temp := 76.0
		if m == 90 {
			temp = 75.5
		}
		st, a = Evaluate(st, cool(m, temp), params)
		if a == Alert {
			alerts++
		}
	}
	assert.Zero(t, alerts)

	// Below set point in cooling is not lagging.
	st = State{}
	for m := 0; m <= 300; m += 5 {
		st, a = Evaluate(st, cool(m, 60), params)
		assert.Equal(t, None, a)
	}

	// Resolves when back within margin.
	st = State{}
	for m := 0; m <= 90; m += 5 {
		st, _ = Evaluate(st, cool(m, 76), params)
	}
	_, a = Evaluate(st, cool(95, 74.9), params)
	assert.Equal(t, Resolve, a)
}

func TestSamplesStayBounded(t *testing.T) {
	var st State
	for m := 0; m <= 24*60; m++ {
		st, _ = Evaluate(st, heatIn(m, 60), params)
	}
	assert.LessOrEqual(t, len(st.Samples), 92)
}

// ---- Monitor against a real schema ----

type fakeTemps map[string]float64

func (f fakeTemps) GetTemperature(id string) (float64, bool) {
	t, ok := f[id]
	return t, ok
}

func TestMonitorSendsAlertAndResolve(t *testing.T) {
	conn, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	schema, err := os.ReadFile("../../db/schema.sql")
	require.NoError(t, err)
	_, err = conn.Exec(string(schema))
	require.NoError(t, err)
	_, err = conn.Exec(`INSERT INTO system (id, system_mode) VALUES (1, 'heating')`)
	require.NoError(t, err)
	_, err = conn.Exec(`INSERT INTO sensors (id, bus) VALUES ('basement_sensor', 'x')`)
	require.NoError(t, err)
	_, err = conn.Exec(`INSERT INTO zones (id, label, setpoint, mode, capabilities, sensor_id) VALUES ('basement', 'Basement', 70, 'heating', '["heating"]', 'basement_sensor')`)
	require.NoError(t, err)

	temps := fakeTemps{"basement_sensor": 65}
	m := NewMonitor(conn, temps, 3, 90)
	now := t0
	m.now = func() time.Time { return now }
	rec := &notifications.Recorder{}
	m.notify = rec.Notify

	for i := 0; i <= 18; i++ { // 0..90 minutes
		m.Check()
		now = now.Add(5 * time.Minute)
	}
	evs := rec.Events()
	require.Len(t, evs, 1)
	assert.Equal(t, "HVAC: Basement not warming up", evs[0].Title)
	assert.Equal(t, notifications.ClassCritical, evs[0].Class)

	temps["basement_sensor"] = 68
	m.Check()
	evs = rec.Events()
	require.Len(t, evs, 2)
	assert.Equal(t, "HVAC: Basement back on track", evs[1].Title)
	assert.Equal(t, notifications.ClassResolved, evs[1].Class)

	// A radiant loop in maintenance stops tracking.
	_, err = conn.Exec(`INSERT INTO devices (name, pin_number, pin_active_high, min_on, min_off, online, active_modes, device_type, role, zone_id)
		VALUES ('basement_radiant_loop', 16, 0, 1, 1, 0, '["heating"]', 'radiant_floor', 'distributor', 'basement')`)
	require.NoError(t, err)
	assert.True(t, m.zoneInMaintenance("basement"))
	temps["basement_sensor"] = 60
	for i := 0; i <= 40; i++ {
		now = now.Add(5 * time.Minute)
		m.Check()
	}
	assert.Len(t, rec.Events(), 2, "no alert while distribution is in maintenance")
}
