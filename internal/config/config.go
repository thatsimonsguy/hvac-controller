package config

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"

	"github.com/rs/zerolog"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
)

// FailsafeIgnoredZones lists zones the failsafe controller does not protect (it never triggers or
// blocks a system override). It lives here rather than in failsafecontroller so config validation
// can apply the failsafe-compatibility check to non-ignored zones without an import cycle.
var FailsafeIgnoredZones = []string{
	"garage",
}

// IsFailsafeIgnoredZone reports whether zoneID is excluded from failsafe evaluation.
func IsFailsafeIgnoredZone(zoneID string) bool {
	for _, ignored := range FailsafeIgnoredZones {
		if zoneID == ignored {
			return true
		}
	}
	return false
}

type GPIO map[string]*model.GPIOPin
type Sensors map[string]string // e.g. "garage_temp" => "28-xxxxxx"

type Config struct {
	ConfigFile         string
	DBPath             string `json:"dbPath"`
	StateFilePath      string `json:"state_file_path"`
	BootScriptFilePath string `json:"boot_script_file_path"`
	OSServicePath      string `json:"os_service_path"`
	MainServicePath    string `json:"main_service_path"`
	LogLevel           zerolog.Level
	SafeMode           bool `json:"safe_mode"`

	HeatingThreshold      float64 `json:"heating_threshold"`
	CoolingThreshold      float64 `json:"cooling_threshold"`
	ZoneMaxTemp           float64 `json:"zone_max_temp"`
	ZoneMinTemp           float64 `json:"zone_min_temp"`
	SystemOverrideMaxTemp float64 `json:"system_override_max_temp"` // TODO create async system protection override handler that heats
	SystemOverrideMinTemp float64 `json:"system_override_min_temp"` //       or cools to maintain interior zones within safe min/max
	Spread                float64 `json:"spread"`
	SecondaryMargin       float64 `json:"secondary_margin"`
	TertiaryMargin        float64 `json:"tertiary_margin"`

	RoleRotationMinutes int `json:"role_rotation_minutes"`
	PollIntervalSeconds int `json:"poll_interval_seconds"`

	TempSensorBusGPIO    int  `json:"temp_sensor_bus_gpio"`
	MainPowerGPIO        int  `json:"main_power_gpio"`
	MainPowerActiveHigh  bool `json:"main_power_active_high"`
	RelayBoardActiveHigh bool `json:"relay_board_active_high"`

	Zones         []model.Zone            `json:"zones"`
	DeviceConfig  DeviceConfig            `json:"devices"`
	SystemSensors map[string]model.Sensor `json:"system_sensors"`

	EnableDatadog bool     `json:"enable_datadog"`
	DDAgentAddr   string   `json:"dd_agent_addr"`
	DDNamespace   string   `json:"dd_namespace"`
	DDTags        []string `json:"dd_tags"`

	// Notifications go to a Gotify server. The token is never in config: it comes from the
	// GOTIFY_TOKEN environment variable. notify_level is "critical" (default) or "info".
	GotifyURL   string `json:"gotify_url"`
	NotifyLevel string `json:"notify_level"`
	// A heating (cooling) zone that stays at least ZoneLagAlertDegrees below (above) its set point
	// for ZoneLagAlertMinutes without improving triggers a notification.
	ZoneLagAlertDegrees float64 `json:"zone_lag_alert_degrees"`
	ZoneLagAlertMinutes int     `json:"zone_lag_alert_minutes"`

	TempAnomalyMaxDelta    float64 `json:"temp_anomaly_max_delta"`
	TempAnomalyGarageDelta float64 `json:"temp_anomaly_garage_delta"`
	TempMaxAnomalies       int     `json:"temp_max_anomalies"`
	TempHistorySize        int     `json:"temp_history_size"`
}

// DeviceConfig and related structs

type DeviceConfig struct {
	HeatPumps         HeatPumpGroup    `json:"heat_pumps"`
	AirHandlers       AirHandlerGroup  `json:"air_handlers"`
	Boilers           BoilerGroup      `json:"boilers"`
	RadiantFloorLoops RadiantLoopGroup `json:"radiant_floor_loops"`
}

type HeatPumpGroup struct {
	DeviceProfile DeviceProfile    `json:"device_profile"`
	Devices       []HeatPumpConfig `json:"devices"`
}

type AirHandlerGroup struct {
	DeviceProfile DeviceProfile      `json:"device_profile"`
	Devices       []AirHandlerConfig `json:"devices"`
}

type BoilerGroup struct {
	DeviceProfile DeviceProfile  `json:"device_profile"`
	Devices       []BoilerConfig `json:"devices"`
}

type RadiantLoopGroup struct {
	DeviceProfile DeviceProfile       `json:"device_profile"`
	Devices       []RadiantLoopConfig `json:"devices"`
}

type DeviceProfile struct {
	MinTimeOn   int      `json:"min_time_on"`
	MinTimeOff  int      `json:"min_time_off"`
	ActiveModes []string `json:"active_modes"`
}

type HeatPumpConfig struct {
	Name    string `json:"name"`
	Pin     int    `json:"pin"`
	ModePin int    `json:"mode_pin"`
}

type AirHandlerConfig struct {
	Name        string `json:"name"`
	Pin         int    `json:"pin"`
	CircPumpPin int    `json:"circ_pump_pin"`
	Zone        string `json:"zone"`
}

type BoilerConfig struct {
	Name string `json:"name"`
	Pin  int    `json:"pin"`
}

type RadiantLoopConfig struct {
	Name string `json:"name"`
	Pin  int    `json:"pin"`
	Zone string `json:"zone"`
}

// Load parses config file and CLI flags
func Load() *Config {
	var path string
	var logLevel string
	var safeMode bool

	flag.StringVar(&path, "config-file", "config.json", "Path to controller config file")
	flag.StringVar(&logLevel, "log-level", "info", "Log level (debug, info, warn, error)")
	flag.BoolVar(&safeMode, "safe-mode", false, "Run in dry mode without energizing GPIO")
	flag.Parse()

	f, err := os.Open(path)
	if err != nil {
		panic(fmt.Sprintf("Failed to open config file: %s", err))
	}
	defer f.Close()

	var cfg Config
	cfg.applyNotificationDefaults()
	if err := json.NewDecoder(f).Decode(&cfg); err != nil {
		panic(fmt.Sprintf("Failed to parse config file: %s", err))
	}

	cfg.ConfigFile = path
	cfg.LogLevel = parseLogLevel(logLevel)
	cfg.SafeMode = safeMode

	cfg.validate()
	cfg.validateNotifications()
	return &cfg
}

// Notification setting defaults, used when the key is absent from config.json.
const (
	DefaultNotifyLevel         = "critical"
	DefaultZoneLagAlertDegrees = 3.0
	DefaultZoneLagAlertMinutes = 90
)

// applyNotificationDefaults fills notification settings before config.json is decoded, so absent
// keys keep their defaults while an explicit (possibly invalid) value is still seen by validation.
func (cfg *Config) applyNotificationDefaults() {
	cfg.NotifyLevel = DefaultNotifyLevel
	cfg.ZoneLagAlertDegrees = DefaultZoneLagAlertDegrees
	cfg.ZoneLagAlertMinutes = DefaultZoneLagAlertMinutes
}

// validateNotifications checks the notification settings. Kept apart from validate() so tests that
// build a bare Config for the structural checks are unaffected.
func (cfg *Config) validateNotifications() {
	if cfg.NotifyLevel != "critical" && cfg.NotifyLevel != "info" {
		panic(fmt.Sprintf("notify_level %q is invalid: must be \"critical\" or \"info\"", cfg.NotifyLevel))
	}
	if cfg.GotifyURL != "" {
		u, err := url.Parse(cfg.GotifyURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			panic(fmt.Sprintf("gotify_url %q is invalid: must be an http(s) URL such as https://gotify.example.com", cfg.GotifyURL))
		}
		if u.User != nil || u.RawQuery != "" {
			panic("gotify_url must not contain credentials or a query string; the token comes from GOTIFY_TOKEN")
		}
	}
	if cfg.ZoneLagAlertDegrees <= 0 || cfg.ZoneLagAlertDegrees > 20 {
		panic(fmt.Sprintf("zone_lag_alert_degrees %.1f is invalid: must be greater than 0 and at most 20", cfg.ZoneLagAlertDegrees))
	}
	if cfg.ZoneLagAlertMinutes < 10 || cfg.ZoneLagAlertMinutes > 1440 {
		panic(fmt.Sprintf("zone_lag_alert_minutes %d is invalid: must be between 10 and 1440", cfg.ZoneLagAlertMinutes))
	}
}

func parseLogLevel(level string) zerolog.Level {
	switch level {
	case "debug":
		return zerolog.DebugLevel
	case "warn":
		return zerolog.WarnLevel
	case "error":
		return zerolog.ErrorLevel
	default:
		return zerolog.InfoLevel
	}
}

// ZoneSetpointLimits returns the allowed setpoint range for a zone: its own min_temp / max_temp
// from config.json when set, otherwise the global zone_min_temp / zone_max_temp. Zones not present
// in config get the global range.
func (cfg *Config) ZoneSetpointLimits(zoneID string) (float64, float64) {
	min, max := cfg.ZoneMinTemp, cfg.ZoneMaxTemp
	for _, z := range cfg.Zones {
		if z.ID != zoneID {
			continue
		}
		if z.MinTemp != nil {
			min = *z.MinTemp
		}
		if z.MaxTemp != nil {
			max = *z.MaxTemp
		}
		break
	}
	return min, max
}

func (cfg *Config) validate() {
	// Validate unique zone IDs
	zoneIDs := make(map[string]bool)
	for _, z := range cfg.Zones {
		if zoneIDs[z.ID] {
			panic(fmt.Sprintf("Duplicate zone ID found: %s", z.ID))
		}
		zoneIDs[z.ID] = true
	}

	// Validate device zone references
	for _, ah := range cfg.DeviceConfig.AirHandlers.Devices {
		if !zoneIDs[ah.Zone] {
			panic(fmt.Sprintf("Air handler %s references unknown zone ID: %s", ah.Name, ah.Zone))
		}
	}
	for _, rf := range cfg.DeviceConfig.RadiantFloorLoops.Devices {
		if !zoneIDs[rf.Zone] {
			panic(fmt.Sprintf("Radiant loop %s references unknown zone ID: %s", rf.Name, rf.Zone))
		}
	}

	// Validate GPIO pin uniqueness
	usedPins := make(map[int]string)

	check := func(pin int, label string) {
		if existing, exists := usedPins[pin]; exists {
			panic(fmt.Sprintf("GPIO pin conflict: %s and %s both use pin %d", existing, label, pin))
		}
		usedPins[pin] = label
	}

	check(cfg.TempSensorBusGPIO, "temp_sensor_bus_gpio")
	check(cfg.MainPowerGPIO, "main_power_gpio")

	for _, hp := range cfg.DeviceConfig.HeatPumps.Devices {
		check(hp.Pin, hp.Name+".pin")
		check(hp.ModePin, hp.Name+".mode_pin")
	}
	for _, ah := range cfg.DeviceConfig.AirHandlers.Devices {
		check(ah.Pin, ah.Name+".pin")
		check(ah.CircPumpPin, ah.Name+".circ_pump_pin")
	}
	for _, b := range cfg.DeviceConfig.Boilers.Devices {
		check(b.Pin, b.Name+".pin")
	}
	for _, rf := range cfg.DeviceConfig.RadiantFloorLoops.Devices {
		check(rf.Pin, rf.Name+".pin")
	}
	// Validate per-zone setpoint limits. A zone the failsafe protects must not be able to hold a
	// setpoint that would trip (or never clear) a failsafe override, so its range has to sit
	// inside the failsafe band narrowed by the clear spread on both ends.
	for _, z := range cfg.Zones {
		min, max := cfg.ZoneSetpointLimits(z.ID)
		if min >= max {
			panic(fmt.Sprintf("Zone %s setpoint limits invalid: min_temp %.1f must be less than max_temp %.1f", z.ID, min, max))
		}
		if z.Setpoint < min || z.Setpoint > max {
			panic(fmt.Sprintf("Zone %s setpoint %.1f is outside its range %.1f-%.1f", z.ID, z.Setpoint, min, max))
		}
		if IsFailsafeIgnoredZone(z.ID) {
			continue
		}
		safeMin := cfg.SystemOverrideMinTemp + cfg.Spread
		safeMax := cfg.SystemOverrideMaxTemp - cfg.Spread
		if min < safeMin {
			panic(fmt.Sprintf("Zone %s min_temp %.1f is below the failsafe-safe minimum %.1f (system_override_min_temp + spread)", z.ID, min, safeMin))
		}
		if max > safeMax {
			panic(fmt.Sprintf("Zone %s max_temp %.1f is above the failsafe-safe maximum %.1f (system_override_max_temp - spread)", z.ID, max, safeMax))
		}
	}
}
