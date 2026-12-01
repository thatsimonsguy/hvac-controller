package buffercontroller_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/thatsimonsguy/hvac-controller/internal/config"
	"github.com/thatsimonsguy/hvac-controller/internal/controllers/buffercontroller"
	"github.com/thatsimonsguy/hvac-controller/internal/device"
	"github.com/thatsimonsguy/hvac-controller/internal/gpio"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
)

// stubCurrentlyActive replaces gpio.CurrentlyActive so tests never shell out to pinctrl.
func stubCurrentlyActive(fn func(model.GPIOPin) bool) (restore func()) {
	orig := gpio.CurrentlyActive
	gpio.CurrentlyActive = fn
	return func() { gpio.CurrentlyActive = orig }
}

func maintenanceTestCfg() *config.Config {
	return &config.Config{
		DeviceConfig: config.DeviceConfig{
			HeatPumps: config.HeatPumpGroup{
				DeviceProfile: config.DeviceProfile{
					MinTimeOff: 1, // minutes
				},
			},
		},
		HeatingThreshold:    60.0,
		CoolingThreshold:    75.0,
		Spread:              2.0,
		SecondaryMargin:     1.0,
		TertiaryMargin:      2.0,
		RoleRotationMinutes: 10,
		PollIntervalSeconds: 10,
	}
}

func newTestHeatPump(name string, online bool, isPrimary bool, pin int) *model.HeatPump {
	return &model.HeatPump{
		Device: model.Device{
			Name:   name,
			Online: online,
			Pin:    model.GPIOPin{Number: pin, ActiveHigh: true},
		},
		ModePin:     model.GPIOPin{Number: pin + 100, ActiveHigh: true},
		IsPrimary:   isPrimary,
		LastRotated: time.Now(),
	}
}

func newTestBoiler(name string, online bool, pin int) *model.Boiler {
	return &model.Boiler{
		Device: model.Device{
			Name:   name,
			Online: online,
			Pin:    model.GPIOPin{Number: pin, ActiveHigh: true},
		},
	}
}

// RefreshSources must tolerate missing (nil) sources: GetHeatSources may return no secondary heat
// pump and/or no boiler. None of these cases may panic, and with nothing online there is simply
// nothing to control this cycle.
func TestRefreshSourcesNilSafety(t *testing.T) {
	restore := OverrideEnvCfg(maintenanceTestCfg())
	defer restore()
	defer stubCurrentlyActive(func(model.GPIOPin) bool { return false })()

	tests := []struct {
		name          string
		mode          string
		sources       buffercontroller.HeatSources
		wantPrimary   string // "" means nil
		wantSecondary string
		wantTertiary  string
	}{
		{
			name: "heating: both pumps offline, no boiler",
			mode: "heating",
			sources: buffercontroller.HeatSources{
				Primary:   newTestHeatPump("hp1", false, true, 1),
				Secondary: newTestHeatPump("hp2", false, false, 2),
			},
		},
		{
			name: "cooling: both pumps offline, no boiler",
			mode: "cooling",
			sources: buffercontroller.HeatSources{
				Primary:   newTestHeatPump("hp1", false, true, 1),
				Secondary: newTestHeatPump("hp2", false, false, 2),
			},
		},
		{
			name: "heating: primary offline, no secondary, no boiler",
			mode: "heating",
			sources: buffercontroller.HeatSources{
				Primary: newTestHeatPump("hp1", false, true, 1),
			},
		},
		{
			name: "heating: primary online, no secondary, no boiler",
			mode: "heating",
			sources: buffercontroller.HeatSources{
				Primary: newTestHeatPump("hp1", true, true, 1),
			},
			wantPrimary: "hp1",
		},
		{
			name: "heating: primary online, no secondary, boiler online",
			mode: "heating",
			sources: buffercontroller.HeatSources{
				Primary:  newTestHeatPump("hp1", true, true, 1),
				Tertiary: newTestBoiler("boiler1", true, 3),
			},
			wantPrimary:  "hp1",
			wantTertiary: "boiler1",
		},
		{
			name: "heating: only secondary online, no boiler",
			mode: "heating",
			sources: buffercontroller.HeatSources{
				Primary:   newTestHeatPump("hp1", false, true, 1),
				Secondary: newTestHeatPump("hp2", true, false, 2),
			},
			wantPrimary: "hp2",
		},
		{
			name:    "heating: no sources at all",
			mode:    "heating",
			sources: buffercontroller.HeatSources{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbConn := setupTestDB(t)
			defer dbConn.Close()
			setTestSystemMode(t, dbConn, tt.mode)

			refresher := buffercontroller.SourceRefresher{
				Provider: &MockHeatSourcesProvider{HeatSources: tt.sources},
			}

			var got buffercontroller.HeatSources
			assert.NotPanics(t, func() { got = refresher.RefreshSources(dbConn) })

			if tt.wantPrimary == "" {
				assert.Nil(t, got.Primary)
			} else if assert.NotNil(t, got.Primary) {
				assert.Equal(t, tt.wantPrimary, got.Primary.Name)
			}
			if tt.wantSecondary == "" {
				assert.Nil(t, got.Secondary)
			} else if assert.NotNil(t, got.Secondary) {
				assert.Equal(t, tt.wantSecondary, got.Secondary.Name)
			}
			if tt.wantTertiary == "" {
				assert.Nil(t, got.Tertiary)
			} else if assert.NotNil(t, got.Tertiary) {
				assert.Equal(t, tt.wantTertiary, got.Tertiary.Name)
			}
		})
	}
}

func TestGetHeatSourcesReturnsOfflineBoiler(t *testing.T) {
	dbConn := setupTestDB(t)
	defer dbConn.Close()
	now := time.Now()
	insertTestHeatPump(t, dbConn, "hp1", false, true, now, now)
	insertTestHeatPump(t, dbConn, "hp2", false, false, now, now)
	insertTestBoiler(t, dbConn, "boiler1", false, now)

	sources := buffercontroller.GetHeatSources(dbConn)

	// the offline boiler must still be visible so it can be forced off if running
	if assert.NotNil(t, sources.Tertiary) {
		assert.Equal(t, "boiler1", sources.Tertiary.Name)
		assert.False(t, sources.Tertiary.Online)
	}
}

func TestRefreshSourcesForcesOffMaintenanceSources(t *testing.T) {
	restore := OverrideEnvCfg(maintenanceTestCfg())
	defer restore()

	origCanToggle := device.CanToggle
	origDeactivateHP := device.DeactivateHeatPump
	origDeactivateBoiler := device.DeactivateBoiler
	origActivateHP := device.ActivateHeatPump
	origActivateBoiler := device.ActivateBoiler
	defer func() {
		device.CanToggle = origCanToggle
		device.DeactivateHeatPump = origDeactivateHP
		device.DeactivateBoiler = origDeactivateBoiler
		device.ActivateHeatPump = origActivateHP
		device.ActivateBoiler = origActivateBoiler
	}()

	type result struct {
		deactivated []string
		activated   []string
		canToggled  []string
		sources     buffercontroller.HeatSources
	}

	run := func(t *testing.T, mode string, sources buffercontroller.HeatSources, activePins map[int]bool, canToggle bool) result {
		var r result
		defer stubCurrentlyActive(func(p model.GPIOPin) bool { return activePins[p.Number] })()
		device.CanToggle = func(d *model.Device, _ time.Time) bool {
			r.canToggled = append(r.canToggled, d.Name)
			return canToggle
		}
		device.DeactivateHeatPump = func(hp *model.HeatPump, _ *sql.DB) { r.deactivated = append(r.deactivated, hp.Name) }
		device.DeactivateBoiler = func(b *model.Boiler, _ *sql.DB) { r.deactivated = append(r.deactivated, b.Name) }
		device.ActivateHeatPump = func(hp *model.HeatPump, _ *sql.DB) { r.activated = append(r.activated, hp.Name) }
		device.ActivateBoiler = func(b *model.Boiler, _ *sql.DB) { r.activated = append(r.activated, b.Name) }

		dbConn := setupTestDB(t)
		defer dbConn.Close()
		setTestSystemMode(t, dbConn, mode)

		refresher := buffercontroller.SourceRefresher{Provider: &MockHeatSourcesProvider{HeatSources: sources}}
		assert.NotPanics(t, func() { r.sources = refresher.RefreshSources(dbConn) })
		return r
	}

	allModes := []string{"heating", "cooling", "off", "circulate"}

	t.Run("all sources in maintenance and running are forced off in every mode", func(t *testing.T) {
		for _, mode := range allModes {
			t.Run(mode, func(t *testing.T) {
				r := run(t, mode, buffercontroller.HeatSources{
					Primary:   newTestHeatPump("hp1", false, true, 1),
					Secondary: newTestHeatPump("hp2", false, false, 2),
					Tertiary:  newTestBoiler("boiler1", false, 3),
				}, map[int]bool{1: true, 2: true, 3: true}, true)

				assert.ElementsMatch(t, []string{"hp1", "hp2", "boiler1"}, r.deactivated)
				assert.Empty(t, r.activated)
				assert.Nil(t, r.sources.Primary)
				assert.Nil(t, r.sources.Secondary)
				assert.Nil(t, r.sources.Tertiary)
			})
		}
	})

	t.Run("running maintenance sources are not forced off before min on time", func(t *testing.T) {
		for _, mode := range allModes {
			t.Run(mode, func(t *testing.T) {
				r := run(t, mode, buffercontroller.HeatSources{
					Primary:   newTestHeatPump("hp1", false, true, 1),
					Secondary: newTestHeatPump("hp2", false, false, 2),
					Tertiary:  newTestBoiler("boiler1", false, 3),
				}, map[int]bool{1: true, 2: true, 3: true}, false)

				assert.Empty(t, r.deactivated, "min on time must be honored before forcing off")
				assert.ElementsMatch(t, []string{"hp1", "hp2", "boiler1"}, r.canToggled)
				assert.Empty(t, r.activated)
				assert.Nil(t, r.sources.Primary)
				assert.Nil(t, r.sources.Secondary)
				assert.Nil(t, r.sources.Tertiary)
			})
		}
	})

	t.Run("maintenance sources already off are left alone", func(t *testing.T) {
		r := run(t, "heating", buffercontroller.HeatSources{
			Primary:   newTestHeatPump("hp1", false, true, 1),
			Secondary: newTestHeatPump("hp2", false, false, 2),
			Tertiary:  newTestBoiler("boiler1", false, 3),
		}, map[int]bool{}, true)

		assert.Empty(t, r.deactivated, "an already-off source should not be re-deactivated")
		assert.Empty(t, r.activated)
	})

	t.Run("online running sources are never forced off and keep their roles", func(t *testing.T) {
		r := run(t, "heating", buffercontroller.HeatSources{
			Primary:   newTestHeatPump("hp1", true, true, 1),
			Secondary: newTestHeatPump("hp2", true, false, 2),
			Tertiary:  newTestBoiler("boiler1", true, 3),
		}, map[int]bool{1: true, 2: true, 3: true}, true)

		assert.Empty(t, r.deactivated)
		assert.Empty(t, r.activated)
		if assert.NotNil(t, r.sources.Primary) {
			assert.Equal(t, "hp1", r.sources.Primary.Name)
		}
		if assert.NotNil(t, r.sources.Secondary) {
			assert.Equal(t, "hp2", r.sources.Secondary.Name)
		}
		if assert.NotNil(t, r.sources.Tertiary) {
			assert.Equal(t, "boiler1", r.sources.Tertiary.Name)
		}
	})

	t.Run("only the running maintenance pump is forced off; online pump is promoted", func(t *testing.T) {
		r := run(t, "heating", buffercontroller.HeatSources{
			Primary:   newTestHeatPump("hp1", false, true, 1),
			Secondary: newTestHeatPump("hp2", true, false, 2),
			Tertiary:  newTestBoiler("boiler1", true, 3),
		}, map[int]bool{1: true, 2: true, 3: true}, true)

		assert.Equal(t, []string{"hp1"}, r.deactivated)
		if assert.NotNil(t, r.sources.Primary) {
			assert.Equal(t, "hp2", r.sources.Primary.Name)
		}
		assert.Nil(t, r.sources.Secondary)
		if assert.NotNil(t, r.sources.Tertiary) {
			assert.Equal(t, "boiler1", r.sources.Tertiary.Name)
		}
	})

	t.Run("running maintenance boiler is forced off in cooling mode", func(t *testing.T) {
		r := run(t, "cooling", buffercontroller.HeatSources{
			Primary:   newTestHeatPump("hp1", true, true, 1),
			Secondary: newTestHeatPump("hp2", true, false, 2),
			Tertiary:  newTestBoiler("boiler1", false, 3),
		}, map[int]bool{3: true}, true)

		assert.Equal(t, []string{"boiler1"}, r.deactivated)
		assert.Nil(t, r.sources.Tertiary)
	})

	t.Run("offline boiler is never given the tertiary role in heating", func(t *testing.T) {
		r := run(t, "heating", buffercontroller.HeatSources{
			Primary:   newTestHeatPump("hp1", true, true, 1),
			Secondary: newTestHeatPump("hp2", true, false, 2),
			Tertiary:  newTestBoiler("boiler1", false, 3),
		}, map[int]bool{}, true)

		assert.Nil(t, r.sources.Tertiary)
		assert.Empty(t, r.deactivated)
	})
}

// In cooling mode the boiler has no role, so an online boiler still running from heating must be
// forced off by RefreshSources (after its min on time) and must never be energized.
func TestRefreshSourcesForcesOffBoilerInCooling(t *testing.T) {
	restore := OverrideEnvCfg(maintenanceTestCfg())
	defer restore()

	origCanToggle := device.CanToggle
	origDeactivateHP := device.DeactivateHeatPump
	origDeactivateBoiler := device.DeactivateBoiler
	origActivateHP := device.ActivateHeatPump
	origActivateBoiler := device.ActivateBoiler
	defer func() {
		device.CanToggle = origCanToggle
		device.DeactivateHeatPump = origDeactivateHP
		device.DeactivateBoiler = origDeactivateBoiler
		device.ActivateHeatPump = origActivateHP
		device.ActivateBoiler = origActivateBoiler
	}()

	type result struct {
		deactivated []string
		activated   []string
		canToggled  []string
		sources     buffercontroller.HeatSources
	}

	run := func(t *testing.T, mode string, boilerActive bool, canToggle bool) result {
		var r result
		defer stubCurrentlyActive(func(p model.GPIOPin) bool { return p.Number == 3 && boilerActive })()
		device.CanToggle = func(d *model.Device, _ time.Time) bool {
			r.canToggled = append(r.canToggled, d.Name)
			return canToggle
		}
		device.DeactivateHeatPump = func(hp *model.HeatPump, _ *sql.DB) { r.deactivated = append(r.deactivated, hp.Name) }
		device.DeactivateBoiler = func(b *model.Boiler, _ *sql.DB) { r.deactivated = append(r.deactivated, b.Name) }
		device.ActivateHeatPump = func(hp *model.HeatPump, _ *sql.DB) { r.activated = append(r.activated, hp.Name) }
		device.ActivateBoiler = func(b *model.Boiler, _ *sql.DB) { r.activated = append(r.activated, b.Name) }

		dbConn := setupTestDB(t)
		defer dbConn.Close()
		setTestSystemMode(t, dbConn, mode)

		refresher := buffercontroller.SourceRefresher{Provider: &MockHeatSourcesProvider{HeatSources: buffercontroller.HeatSources{
			Primary:   newTestHeatPump("hp1", true, true, 1),
			Secondary: newTestHeatPump("hp2", true, false, 2),
			Tertiary:  newTestBoiler("boiler1", true, 3),
		}}}
		assert.NotPanics(t, func() { r.sources = refresher.RefreshSources(dbConn) })
		return r
	}

	t.Run("online running boiler is forced off in cooling once min on time allows", func(t *testing.T) {
		r := run(t, "cooling", true, true)

		assert.Equal(t, []string{"boiler1"}, r.deactivated)
		assert.Equal(t, []string{"boiler1"}, r.canToggled)
		assert.Empty(t, r.activated)
		assert.Nil(t, r.sources.Tertiary, "roles are unchanged: no tertiary in cooling")
	})

	t.Run("online running boiler is left on in cooling until min on time allows", func(t *testing.T) {
		r := run(t, "cooling", true, false)

		assert.Empty(t, r.deactivated, "min on time must be honored before forcing off")
		assert.Equal(t, []string{"boiler1"}, r.canToggled)
		assert.Empty(t, r.activated)
		assert.Nil(t, r.sources.Tertiary)
	})

	t.Run("online boiler already off in cooling is untouched and not activated", func(t *testing.T) {
		r := run(t, "cooling", false, true)

		assert.Empty(t, r.deactivated)
		assert.Empty(t, r.activated)
		assert.Empty(t, r.canToggled)
		assert.Nil(t, r.sources.Tertiary)
	})

	t.Run("online running boiler is not forced off by RefreshSources outside cooling", func(t *testing.T) {
		// heating: normal threshold logic owns it; off/circulate: EvaluateAndToggle turns it off.
		for _, mode := range []string{"heating", "off", "circulate"} {
			t.Run(mode, func(t *testing.T) {
				r := run(t, mode, true, true)

				assert.Empty(t, r.deactivated)
				assert.Empty(t, r.activated)
				assert.Empty(t, r.canToggled)
				if assert.NotNil(t, r.sources.Tertiary, "boiler keeps the tertiary role") {
					assert.Equal(t, "boiler1", r.sources.Tertiary.Name)
				}
			})
		}
	})
}
