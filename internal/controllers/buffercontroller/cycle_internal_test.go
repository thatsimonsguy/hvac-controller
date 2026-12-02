package buffercontroller

import (
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"

	"github.com/thatsimonsguy/hvac-controller/internal/config"
	"github.com/thatsimonsguy/hvac-controller/internal/device"
	"github.com/thatsimonsguy/hvac-controller/internal/env"
	"github.com/thatsimonsguy/hvac-controller/internal/gpio"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
	"github.com/thatsimonsguy/hvac-controller/internal/notifications"
)

type invalidTempService struct{ calls int }

func (s *invalidTempService) GetTemperature(string) (float64, bool) {
	s.calls++
	return 0, false
}

type fixedProvider struct{ sources HeatSources }

func (p fixedProvider) GetHeatSources(*sql.DB) HeatSources { return p.sources }

// With an invalid buffer reading the cycle must still enforce maintenance mode (forcing off a
// running offline source) and then return without evaluating or energizing any source.
func TestRunBufferCycleInvalidTempStillEnforcesMaintenance(t *testing.T) {
	origCfg := env.Cfg
	origCurrentlyActive := gpio.CurrentlyActive
	origCanToggle := device.CanToggle
	origDeactivateHP := device.DeactivateHeatPump
	origDeactivateBoiler := device.DeactivateBoiler
	origActivateHP := device.ActivateHeatPump
	origActivateBoiler := device.ActivateBoiler
	defer func() {
		env.Cfg = origCfg
		gpio.CurrentlyActive = origCurrentlyActive
		device.CanToggle = origCanToggle
		device.DeactivateHeatPump = origDeactivateHP
		device.DeactivateBoiler = origDeactivateBoiler
		device.ActivateHeatPump = origActivateHP
		device.ActivateBoiler = origActivateBoiler
	}()

	env.Cfg = &config.Config{RoleRotationMinutes: 10, PollIntervalSeconds: 10}

	dbConn, err := sql.Open("sqlite3", ":memory:")
	assert.NoError(t, err)
	defer dbConn.Close()
	schema, err := os.ReadFile("../../../db/schema.sql")
	assert.NoError(t, err)
	_, err = dbConn.Exec(string(schema))
	assert.NoError(t, err)
	_, err = dbConn.Exec(`INSERT INTO system (id, system_mode) VALUES (1, 'heating')`)
	assert.NoError(t, err)

	var deactivated, activated []string
	gpio.CurrentlyActive = func(model.GPIOPin) bool { return true }
	device.CanToggle = func(*model.Device, time.Time) bool { return true }
	device.DeactivateHeatPump = func(hp *model.HeatPump, _ *sql.DB) { deactivated = append(deactivated, hp.Name) }
	device.DeactivateBoiler = func(b *model.Boiler, _ *sql.DB) { deactivated = append(deactivated, b.Name) }
	device.ActivateHeatPump = func(hp *model.HeatPump, _ *sql.DB) { activated = append(activated, hp.Name) }
	device.ActivateBoiler = func(b *model.Boiler, _ *sql.DB) { activated = append(activated, b.Name) }

	refresher := &SourceRefresher{Provider: fixedProvider{sources: HeatSources{
		Primary:   &model.HeatPump{Device: model.Device{Name: "hp1", Online: false}, IsPrimary: true, LastRotated: time.Now()},
		Secondary: &model.HeatPump{Device: model.Device{Name: "hp2", Online: true}, LastRotated: time.Now()},
		Tertiary:  &model.Boiler{Device: model.Device{Name: "boiler1", Online: false}},
	}}}
	temps := &invalidTempService{}

	assert.NotPanics(t, func() { runBufferCycle(dbConn, temps, refresher, "buffer_tank") })

	assert.Equal(t, 1, temps.calls)
	assert.ElementsMatch(t, []string{"hp1", "boiler1"}, deactivated, "maintenance sources are forced off even with an invalid buffer reading")
	assert.Empty(t, activated, "nothing is energized without a valid buffer reading")
}

type fixedTempService struct{ temp float64 }

func (s fixedTempService) GetTemperature(string) (float64, bool) { return s.temp, true }

// A full cycle in cooling mode with an online boiler still running (e.g. left on from heating) must
// turn the boiler off and never energize it, and must not reach GetThreshold for "tertiary" in
// cooling (which would shut the controller down).
func TestRunBufferCycleCoolingForcesOffRunningBoiler(t *testing.T) {
	origCfg := env.Cfg
	origCurrentlyActive := gpio.CurrentlyActive
	origCanToggle := device.CanToggle
	origDeactivateHP := device.DeactivateHeatPump
	origDeactivateBoiler := device.DeactivateBoiler
	origActivateHP := device.ActivateHeatPump
	origActivateBoiler := device.ActivateBoiler
	defer func() {
		env.Cfg = origCfg
		gpio.CurrentlyActive = origCurrentlyActive
		device.CanToggle = origCanToggle
		device.DeactivateHeatPump = origDeactivateHP
		device.DeactivateBoiler = origDeactivateBoiler
		device.ActivateHeatPump = origActivateHP
		device.ActivateBoiler = origActivateBoiler
	}()

	env.Cfg = &config.Config{
		HeatingThreshold:    60.0,
		CoolingThreshold:    75.0,
		Spread:              2.0,
		SecondaryMargin:     1.0,
		TertiaryMargin:      2.0,
		RoleRotationMinutes: 10,
		PollIntervalSeconds: 10,
	}

	dbConn, err := sql.Open("sqlite3", ":memory:")
	assert.NoError(t, err)
	defer dbConn.Close()
	schema, err := os.ReadFile("../../../db/schema.sql")
	assert.NoError(t, err)
	_, err = dbConn.Exec(string(schema))
	assert.NoError(t, err)
	_, err = dbConn.Exec(`INSERT INTO system (id, system_mode) VALUES (1, 'cooling')`)
	assert.NoError(t, err)

	var deactivated, activated []string
	// heat pumps off, boiler (pin 3) on
	gpio.CurrentlyActive = func(p model.GPIOPin) bool { return p.Number == 3 }
	device.CanToggle = func(*model.Device, time.Time) bool { return true }
	device.DeactivateHeatPump = func(hp *model.HeatPump, _ *sql.DB) { deactivated = append(deactivated, hp.Name) }
	device.DeactivateBoiler = func(b *model.Boiler, _ *sql.DB) { deactivated = append(deactivated, b.Name) }
	device.ActivateHeatPump = func(hp *model.HeatPump, _ *sql.DB) { activated = append(activated, hp.Name) }
	device.ActivateBoiler = func(b *model.Boiler, _ *sql.DB) { activated = append(activated, b.Name) }

	refresher := &SourceRefresher{Provider: fixedProvider{sources: HeatSources{
		Primary:   &model.HeatPump{Device: model.Device{Name: "hp1", Online: true, Pin: model.GPIOPin{Number: 1}}, IsPrimary: true, LastRotated: time.Now()},
		Secondary: &model.HeatPump{Device: model.Device{Name: "hp2", Online: true, Pin: model.GPIOPin{Number: 2}}, LastRotated: time.Now()},
		Tertiary:  &model.Boiler{Device: model.Device{Name: "boiler1", Online: true, Pin: model.GPIOPin{Number: 3}}},
	}}}

	// 70F: below the cooling threshold, so no heat pump should be switched either way
	assert.NotPanics(t, func() { runBufferCycle(dbConn, fixedTempService{temp: 70}, refresher, "buffer_tank") })

	assert.Equal(t, []string{"boiler1"}, deactivated, "running boiler is turned off in cooling mode")
	assert.Empty(t, activated, "nothing is energized; the boiler never is in cooling")
}

// The backup boiler firing in heating mode sends the early-warning notification with the buffer
// tank temperature; the control decisions are unchanged.
func TestRunBufferCycleBoilerStartNotifies(t *testing.T) {
	origCfg := env.Cfg
	origCurrentlyActive := gpio.CurrentlyActive
	origCanToggle := device.CanToggle
	origActivateHP := device.ActivateHeatPump
	origActivateBoiler := device.ActivateBoiler
	defer func() {
		env.Cfg = origCfg
		gpio.CurrentlyActive = origCurrentlyActive
		device.CanToggle = origCanToggle
		device.ActivateHeatPump = origActivateHP
		device.ActivateBoiler = origActivateBoiler
	}()
	rec := &notifications.Recorder{}
	defer notifications.SetNotifier(rec)()

	env.Cfg = &config.Config{
		HeatingThreshold: 105, CoolingThreshold: 40, Spread: 5, SecondaryMargin: 10, TertiaryMargin: 30,
		RoleRotationMinutes: 1440, PollIntervalSeconds: 10,
	}

	dbConn, err := sql.Open("sqlite3", ":memory:")
	assert.NoError(t, err)
	defer dbConn.Close()
	schema, err := os.ReadFile("../../../db/schema.sql")
	assert.NoError(t, err)
	_, err = dbConn.Exec(string(schema))
	assert.NoError(t, err)
	_, err = dbConn.Exec(`INSERT INTO system (id, system_mode) VALUES (1, 'heating')`)
	assert.NoError(t, err)

	var activated []string
	gpio.CurrentlyActive = func(model.GPIOPin) bool { return false }
	device.CanToggle = func(*model.Device, time.Time) bool { return true }
	device.ActivateHeatPump = func(hp *model.HeatPump, _ *sql.DB) { activated = append(activated, hp.Name) }
	device.ActivateBoiler = func(b *model.Boiler, _ *sql.DB) { activated = append(activated, b.Name) }

	refresher := &SourceRefresher{Provider: fixedProvider{sources: HeatSources{
		Primary:   &model.HeatPump{Device: model.Device{Name: "hp1", Online: true, Pin: model.GPIOPin{Number: 1}}, IsPrimary: true, LastRotated: time.Now()},
		Secondary: &model.HeatPump{Device: model.Device{Name: "hp2", Online: true, Pin: model.GPIOPin{Number: 2}}, LastRotated: time.Now()},
		Tertiary:  &model.Boiler{Device: model.Device{Name: "boiler1", Online: true, Pin: model.GPIOPin{Number: 3}}},
	}}}

	// 80F: heat pumps start, boiler (on below 75) does not - no notification.
	runBufferCycle(dbConn, fixedTempService{temp: 80}, refresher, "buffer_tank")
	assert.Equal(t, []string{"hp1", "hp2"}, activated)
	assert.Empty(t, rec.Events())

	// 70.4F: boiler starts too.
	activated = nil
	runBufferCycle(dbConn, fixedTempService{temp: 70.4}, refresher, "buffer_tank")
	assert.Equal(t, []string{"hp1", "hp2", "boiler1"}, activated)
	evs := rec.Events()
	if assert.Len(t, evs, 1) {
		assert.Equal(t, notifications.KeyBoilerStarted, evs[0].Key)
		assert.Equal(t, notifications.ClassCritical, evs[0].Class)
		assert.Equal(t, notifications.BoilerCooldown, evs[0].Cooldown)
		assert.Contains(t, evs[0].Message, "The buffer tank is at 70°F.")
	}
}

func TestNotifyBoilerStartedOnlyInHeating(t *testing.T) {
	rec := &notifications.Recorder{}
	defer notifications.SetNotifier(rec)()
	notifyBoilerStarted(model.ModeCooling, 70)
	notifyBoilerStarted(model.ModeOff, 70)
	assert.Empty(t, rec.Events())
	notifyBoilerStarted(model.ModeHeating, 70)
	assert.Len(t, rec.Events(), 1)
}
