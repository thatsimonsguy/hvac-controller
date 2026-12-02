// Package zonelag watches for a zone that is not reaching its set point and sends a notification.
// It only observes: it reads zones, modes, temperatures and device maintenance flags and never
// changes any of them.
package zonelag

import (
	"database/sql"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/thatsimonsguy/hvac-controller/db"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
	"github.com/thatsimonsguy/hvac-controller/internal/notifications"
)

// MinProgress is how much a lagging zone must have moved toward its set point over the window
// (risen when heating, fallen when cooling) to not be reported.
const MinProgress = 0.5

// epsilon absorbs float noise in threshold comparisons.
const epsilon = 1e-9

// Params are the alert thresholds.
type Params struct {
	Margin      float64       // zone_lag_alert_degrees
	Window      time.Duration // zone_lag_alert_minutes
	MinProgress float64       // MinProgress
}

// Input is one observation of a zone.
type Input struct {
	Now            time.Time
	ZoneMode       model.SystemMode
	SystemMode     model.SystemMode
	Setpoint       float64
	Temp           float64
	TempValid      bool
	OverrideActive bool
	Maintenance    bool // any of the zone's distribution devices is in maintenance
}

// Sample is a timestamped temperature.
type Sample struct {
	At   time.Time
	Temp float64
}

// State is the per-zone memory between observations. The zero value is "not tracking, not alerted".
type State struct {
	// Timer: the zone has been lagging continuously since Since under the recorded context.
	Tracking   bool
	Since      time.Time
	Samples    []Sample
	ZoneMode   model.SystemMode
	SystemMode model.SystemMode
	Setpoint   float64

	// Alerted is true after an alert was sent and until the zone gets back within the margin
	// (resolved) or its mode no longer matches the alert (silently re-armed).
	Alerted   bool
	AlertMode model.SystemMode
}

// Action is what the caller should send.
type Action int

const (
	None Action = iota
	Alert
	Resolve
)

func (a Action) String() string {
	switch a {
	case Alert:
		return "alert"
	case Resolve:
		return "resolve"
	}
	return "none"
}

// lagging reports whether temp is at least margin on the wrong side of the set point for mode.
func lagging(mode model.SystemMode, temp, setpoint, margin float64) bool {
	switch mode {
	case model.ModeHeating:
		return setpoint-temp >= margin-epsilon
	case model.ModeCooling:
		return temp-setpoint >= margin-epsilon
	}
	return false
}

// progress is how far temp has moved toward the set point since ref (positive = improving).
func progress(mode model.SystemMode, ref, temp float64) float64 {
	if mode == model.ModeCooling {
		return ref - temp
	}
	return temp - ref
}

func resetTimer(st State) State {
	st.Tracking = false
	st.Since = time.Time{}
	st.Samples = nil
	st.ZoneMode, st.SystemMode, st.Setpoint = "", "", 0
	return st
}

// Evaluate is the pure decision function. Given the previous state and a new observation it
// returns the next state and whether to send an alert or a resolved follow-up.
//
// Alert when: zone mode and system mode are both heating (or both cooling), no failsafe override,
// no distribution device in maintenance, a valid reading, and the zone has been at least Margin on
// the wrong side of its set point continuously for Window, and over the trailing Window it has not
// moved toward the set point by at least MinProgress. Sent once; re-armed when the zone is back
// within the margin (Resolve) or its mode no longer matches the alert (no message).
//
// The timer resets when the set point, zone mode or system mode changes, an override is active, a
// device is in maintenance, the reading is invalid, or the zone is within the margin.
func Evaluate(st State, in Input, p Params) (State, Action) {
	action := None

	// Follow-up for an outstanding alert.
	if st.Alerted {
		if in.ZoneMode != st.AlertMode || in.SystemMode != st.AlertMode {
			// The owner (or the failsafe) changed the mode; the alert no longer applies. Re-arm silently.
			st.Alerted = false
			st.AlertMode = ""
		} else if in.TempValid && !lagging(st.AlertMode, in.Temp, in.Setpoint, p.Margin) {
			st.Alerted = false
			st.AlertMode = ""
			action = Resolve
		}
	}

	eligible := in.TempValid && !in.OverrideActive && !in.Maintenance &&
		(in.ZoneMode == model.ModeHeating || in.ZoneMode == model.ModeCooling) &&
		in.ZoneMode == in.SystemMode
	if !eligible {
		return resetTimer(st), action
	}

	if st.Tracking && (in.ZoneMode != st.ZoneMode || in.SystemMode != st.SystemMode || in.Setpoint != st.Setpoint) {
		st = resetTimer(st)
	}

	if !lagging(in.ZoneMode, in.Temp, in.Setpoint, p.Margin) {
		return resetTimer(st), action
	}

	if !st.Tracking {
		st.Tracking = true
		st.Since = in.Now
		st.ZoneMode, st.SystemMode, st.Setpoint = in.ZoneMode, in.SystemMode, in.Setpoint
		st.Samples = []Sample{{At: in.Now, Temp: in.Temp}}
	} else {
		st.Samples = append(st.Samples, Sample{At: in.Now, Temp: in.Temp})
	}

	// Keep only what the trailing window needs: samples inside it plus the newest one at or before
	// its start (the reference point).
	cutoff := in.Now.Add(-p.Window)
	refIdx := -1
	for i, s := range st.Samples {
		if !s.At.After(cutoff) {
			refIdx = i
		}
	}
	if refIdx > 0 {
		st.Samples = append([]Sample(nil), st.Samples[refIdx:]...)
		refIdx = 0
	}

	if st.Alerted || in.Now.Sub(st.Since) < p.Window || refIdx < 0 {
		return st, action
	}

	ref := st.Samples[refIdx]
	if progress(in.ZoneMode, ref.Temp, in.Temp) < p.MinProgress-epsilon {
		st.Alerted = true
		st.AlertMode = in.ZoneMode
		action = Alert
	}
	return st, action
}

// TemperatureService is the read side of the temperature service.
type TemperatureService interface {
	GetTemperature(sensorID string) (float64, bool)
}

// Monitor holds per-zone state. Timers start fresh at process start (state is in memory only).
type Monitor struct {
	dbConn *sql.DB
	temps  TemperatureService
	params Params
	states map[string]State
	notify func(notifications.Event) bool
	now    func() time.Time
}

// NewMonitor builds a monitor with margin in °F and window in minutes.
func NewMonitor(dbConn *sql.DB, temps TemperatureService, margin float64, minutes int) *Monitor {
	return &Monitor{
		dbConn: dbConn,
		temps:  temps,
		params: Params{Margin: margin, Window: time.Duration(minutes) * time.Minute, MinProgress: MinProgress},
		states: make(map[string]State),
		notify: notifications.Notify,
		now:    time.Now,
	}
}

// Run polls every interval in its own goroutine.
func (m *Monitor) Run(interval time.Duration) {
	go func() {
		log.Info().Float64("margin", m.params.Margin).Dur("window", m.params.Window).Msg("Starting zone set point monitor")
		for {
			time.Sleep(interval)
			m.Check()
		}
	}()
}

// Check observes every zone once.
func (m *Monitor) Check() {
	zones, err := db.GetAllZones(m.dbConn)
	if err != nil {
		log.Error().Err(err).Msg("Zone monitor: could not read zones")
		return
	}
	sys, err := db.GetSystemModeState(m.dbConn)
	if err != nil {
		log.Error().Err(err).Msg("Zone monitor: could not read system mode")
		return
	}
	now := m.now()

	for _, z := range zones {
		temp, valid := m.temps.GetTemperature(z.Sensor.ID)
		in := Input{
			Now:            now,
			ZoneMode:       z.Mode,
			SystemMode:     sys.Mode,
			Setpoint:       z.Setpoint,
			Temp:           temp,
			TempValid:      valid,
			OverrideActive: sys.OverrideActive,
			Maintenance:    m.zoneInMaintenance(z.ID),
		}
		next, action := Evaluate(m.states[z.ID], in, m.params)
		alertMode := m.states[z.ID].AlertMode
		m.states[z.ID] = next

		label := z.Label
		if label == "" {
			label = z.ID
		}
		switch action {
		case Alert:
			log.Warn().Str("zone", z.ID).Float64("temp", temp).Float64("setpoint", z.Setpoint).Msg("Zone not reaching its set point")
			m.notify(notifications.ZoneLagging(z.ID, label, next.AlertMode, temp, z.Setpoint, m.params.Margin, m.params.Window))
		case Resolve:
			log.Info().Str("zone", z.ID).Str("mode", string(alertMode)).Float64("temp", temp).Msg("Zone back within margin of its set point")
			m.notify(notifications.ZoneLagResolved(z.ID, label, temp, z.Setpoint, m.params.Margin))
		}
	}
}

// zoneInMaintenance reports whether any distribution device serving the zone is in maintenance.
func (m *Monitor) zoneInMaintenance(zoneID string) bool {
	if h, _ := db.GetAirHandlerByID(m.dbConn, zoneID); h != nil && !h.Online {
		return true
	}
	if l, _ := db.GetRadiantLoopByID(m.dbConn, zoneID); l != nil && !l.Online {
		return true
	}
	return false
}
