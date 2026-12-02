package config

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
)

func TestParseLogLevel(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected zerolog.Level
	}{
		{"default to info", "", zerolog.InfoLevel},
		{"debug", "debug", zerolog.DebugLevel},
		{"warn", "warn", zerolog.WarnLevel},
		{"error", "error", zerolog.ErrorLevel},
		{"unknown", "weird", zerolog.InfoLevel},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := parseLogLevel(tt.input)
			assert.Equal(t, tt.expected, actual)
		})
	}
}

func TestConfigValidate_UniqueZones(t *testing.T) {
	cfg := &Config{
		Zones: []model.Zone{
			{ID: "zone1"},
			{ID: "zone1"}, // duplicate
		},
	}

	assert.PanicsWithValue(t,
		"Duplicate zone ID found: zone1",
		func() { cfg.validate() },
	)
}

func TestConfigValidate_UnknownZoneReference(t *testing.T) {
	cfg := &Config{
		Zones: []model.Zone{
			{ID: "zone1"},
		},
		DeviceConfig: DeviceConfig{
			AirHandlers: AirHandlerGroup{
				Devices: []AirHandlerConfig{
					{Name: "ah1", Zone: "zoneX"},
				},
			},
		},
	}

	assert.PanicsWithValue(t,
		"Air handler ah1 references unknown zone ID: zoneX",
		func() { cfg.validate() },
	)
}

func TestConfigValidate_GPIOConflict(t *testing.T) {
	cfg := &Config{
		TempSensorBusGPIO: 4,
		MainPowerGPIO:     4, // conflict with above
		Zones:             []model.Zone{{ID: "zone1"}},
	}

	assert.PanicsWithValue(t,
		"GPIO pin conflict: temp_sensor_bus_gpio and main_power_gpio both use pin 4",
		func() { cfg.validate() },
	)
}

func floatPtr(v float64) *float64 { return &v }

// validZoneLimitsConfig mirrors the shipping thresholds: global 60-85, failsafe 50/90, spread 5.
func validZoneLimitsConfig() *Config {
	return &Config{
		TempSensorBusGPIO:     4,
		MainPowerGPIO:         25,
		ZoneMinTemp:           60,
		ZoneMaxTemp:           85,
		SystemOverrideMinTemp: 50,
		SystemOverrideMaxTemp: 90,
		Spread:                5,
		Zones: []model.Zone{
			{ID: "main_floor", Setpoint: 70},
			{ID: "garage", Setpoint: 55, MinTemp: floatPtr(50), MaxTemp: floatPtr(70)},
		},
	}
}

func TestZoneSetpointLimits(t *testing.T) {
	cfg := validZoneLimitsConfig()
	cfg.Zones = append(cfg.Zones, model.Zone{ID: "partial", Setpoint: 70, MaxTemp: floatPtr(75)})

	tests := []struct {
		zoneID  string
		wantMin float64
		wantMax float64
	}{
		{"main_floor", 60, 85}, // no per-zone limits: global
		{"garage", 50, 70},     // both per-zone
		{"partial", 60, 75},    // min falls back to global, max per-zone
		{"unknown", 60, 85},    // not in config: global
	}
	for _, tt := range tests {
		t.Run(tt.zoneID, func(t *testing.T) {
			min, max := cfg.ZoneSetpointLimits(tt.zoneID)
			assert.Equal(t, tt.wantMin, min)
			assert.Equal(t, tt.wantMax, max)
		})
	}
}

func TestConfigValidate_ZoneLimitsValid(t *testing.T) {
	cfg := validZoneLimitsConfig()
	// garage is ignored by the failsafe, so its 50 minimum (below 50+5) is allowed
	assert.NotPanics(t, func() { cfg.validate() })
}

func TestConfigValidate_ZoneLimitsInvalid(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(cfg *Config)
		panic  string
	}{
		{
			"min not below max",
			func(cfg *Config) { cfg.Zones[1].MinTemp = floatPtr(70) },
			"Zone garage setpoint limits invalid: min_temp 70.0 must be less than max_temp 70.0",
		},
		{
			"setpoint below zone range",
			func(cfg *Config) { cfg.Zones[1].Setpoint = 45 },
			"Zone garage setpoint 45.0 is outside its range 50.0-70.0",
		},
		{
			"setpoint above global range",
			func(cfg *Config) { cfg.Zones[0].Setpoint = 90 },
			"Zone main_floor setpoint 90.0 is outside its range 60.0-85.0",
		},
		{
			"non-ignored zone min inside failsafe clear band",
			func(cfg *Config) { cfg.Zones[0].MinTemp = floatPtr(54) },
			"Zone main_floor min_temp 54.0 is below the failsafe-safe minimum 55.0 (system_override_min_temp + spread)",
		},
		{
			"non-ignored zone max inside failsafe clear band",
			func(cfg *Config) { cfg.Zones[0].MaxTemp = floatPtr(86) },
			"Zone main_floor max_temp 86.0 is above the failsafe-safe maximum 85.0 (system_override_max_temp - spread)",
		},
		{
			"global limits outside failsafe band apply to zones without overrides",
			func(cfg *Config) { cfg.ZoneMinTemp = 50 },
			"Zone main_floor min_temp 50.0 is below the failsafe-safe minimum 55.0 (system_override_min_temp + spread)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validZoneLimitsConfig()
			tt.mutate(cfg)
			assert.PanicsWithValue(t, tt.panic, func() { cfg.validate() })
		})
	}
}

// The shipping config.json must pass validation, including per-zone setpoint limits.
func TestShippingConfigValidates(t *testing.T) {
	f, err := os.Open("../../config.json")
	if !assert.NoError(t, err) {
		return
	}
	defer f.Close()

	var cfg Config
	cfg.applyNotificationDefaults()
	if !assert.NoError(t, json.NewDecoder(f).Decode(&cfg)) {
		return
	}
	assert.NotPanics(t, func() { cfg.validate() })
	assert.NotPanics(t, func() { cfg.validateNotifications() })
	assert.Equal(t, "https://notify.matthewpsimons.com", cfg.GotifyURL)
	assert.Equal(t, "critical", cfg.NotifyLevel)
	assert.Equal(t, 3.0, cfg.ZoneLagAlertDegrees)
	assert.Equal(t, 90, cfg.ZoneLagAlertMinutes)

	min, max := cfg.ZoneSetpointLimits("garage")
	assert.Equal(t, 50.0, min)
	assert.Equal(t, 70.0, max)
	min, max = cfg.ZoneSetpointLimits("main_floor")
	assert.Equal(t, 60.0, min)
	assert.Equal(t, 85.0, max)
	assert.True(t, IsFailsafeIgnoredZone("garage"))
	assert.False(t, IsFailsafeIgnoredZone("main_floor"))
}

func decodeWithDefaults(t *testing.T, js string) *Config {
	t.Helper()
	var cfg Config
	cfg.applyNotificationDefaults()
	if err := json.Unmarshal([]byte(js), &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return &cfg
}

func TestNotificationDefaultsWhenAbsent(t *testing.T) {
	cfg := decodeWithDefaults(t, `{}`)
	assert.Equal(t, "critical", cfg.NotifyLevel)
	assert.Equal(t, 3.0, cfg.ZoneLagAlertDegrees)
	assert.Equal(t, 90, cfg.ZoneLagAlertMinutes)
	assert.Equal(t, "", cfg.GotifyURL, "no URL means notifications are disabled, not an error")
	assert.NotPanics(t, func() { cfg.validateNotifications() })
}

func TestNotificationSettingsValidation(t *testing.T) {
	ok := []string{
		`{"notify_level":"info"}`,
		`{"notify_level":"critical","gotify_url":"https://notify.example.com"}`,
		`{"gotify_url":"http://192.168.1.10:8080/gotify/"}`,
		`{"zone_lag_alert_degrees":0.5,"zone_lag_alert_minutes":10}`,
		`{"zone_lag_alert_degrees":20,"zone_lag_alert_minutes":1440}`,
	}
	for _, js := range ok {
		cfg := decodeWithDefaults(t, js)
		assert.NotPanics(t, func() { cfg.validateNotifications() }, js)
	}

	bad := []string{
		`{"notify_level":"warning"}`,
		`{"notify_level":""}`,
		`{"gotify_url":"notify.example.com"}`,
		`{"gotify_url":"ftp://notify.example.com"}`,
		`{"gotify_url":"https://user:pass@notify.example.com"}`,
		`{"gotify_url":"https://notify.example.com/?token=abc"}`,
		`{"zone_lag_alert_degrees":0}`,
		`{"zone_lag_alert_degrees":-1}`,
		`{"zone_lag_alert_degrees":25}`,
		`{"zone_lag_alert_minutes":0}`,
		`{"zone_lag_alert_minutes":5}`,
		`{"zone_lag_alert_minutes":2000}`,
	}
	for _, js := range bad {
		cfg := decodeWithDefaults(t, js)
		assert.Panics(t, func() { cfg.validateNotifications() }, js)
	}
}
