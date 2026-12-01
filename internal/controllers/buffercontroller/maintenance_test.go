package buffercontroller_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/thatsimonsguy/hvac-controller/internal/config"
	"github.com/thatsimonsguy/hvac-controller/internal/controllers/buffercontroller"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
)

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
