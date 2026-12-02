package buffercontroller

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/thatsimonsguy/hvac-controller/db"
	"github.com/thatsimonsguy/hvac-controller/internal/datadog"
	"github.com/thatsimonsguy/hvac-controller/internal/device"
	"github.com/thatsimonsguy/hvac-controller/internal/env"
	"github.com/thatsimonsguy/hvac-controller/internal/gpio"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
	"github.com/thatsimonsguy/hvac-controller/internal/notifications"
	"github.com/thatsimonsguy/hvac-controller/system/shutdown"
)

type HeatSources struct {
	Primary   *model.HeatPump
	Secondary *model.HeatPump
	Tertiary  *model.Boiler
}

type HeatSourcesProvider interface {
	GetHeatSources(dbConn *sql.DB) HeatSources
}

type SourceRefresher struct {
	Provider HeatSourcesProvider
}

type RealProvider struct{}

func (RealProvider) GetHeatSources(dbConn *sql.DB) HeatSources {
	return GetHeatSources(dbConn)
}

type TemperatureService interface {
	GetTemperature(sensorID string) (float64, bool)
}

func RunBufferController(dbConn *sql.DB, tempService TemperatureService) {
	go func() {
		log.Info().Msg("Starting buffer tank controller")

		sensor, err := db.GetSensorByID(dbConn, "buffer_tank")
		if err != nil {
			log.Error().Err(err).Str("sensor id", "buffer_tank").Msg("Could not retrieve sensor")
		}

		// Create SourceRefresher with the real provider
		refresher := SourceRefresher{Provider: RealProvider{}}

		// Sleep once at startup to honor min-off duration
		sleepDuration := time.Duration(env.Cfg.DeviceConfig.HeatPumps.DeviceProfile.MinTimeOff) * time.Minute
		log.Info().Dur("sleep", sleepDuration).Msg("Initial delay to avoid startup flapping")
		time.Sleep(sleepDuration)

		for {
			runBufferCycle(dbConn, tempService, &refresher, sensor.ID)

			// always wait the poll interval, including after an invalid buffer reading, so the loop never spins
			time.Sleep(time.Duration(env.Cfg.PollIntervalSeconds) * time.Second)
		}
	}()
}

// runBufferCycle performs one buffer controller evaluation. Heat sources are refreshed (which also
// forces off any source in maintenance mode) before the buffer temperature is checked, so
// maintenance enforcement happens even when the buffer reading is invalid.
func runBufferCycle(dbConn *sql.DB, tempService TemperatureService, refresher *SourceRefresher, sensorID string) {
	// refresh current source list to handle rotations and maintenance drops
	sources := refresher.RefreshSources(dbConn)

	// get buffer tank temp
	bufferTemp, valid := tempService.GetTemperature(sensorID)
	if !valid {
		log.Warn().Msg("No valid temperature reading available for buffer tank")
		return
	}

	datadog.Gauge("buffer_tank.temperature", bufferTemp, "component:sensor")

	// get system mode
	mode, err := db.GetSystemMode(dbConn)
	if err != nil {
		log.Error().Err(err).Msg("Could nor retrieve system mode from db")
	}

	if err := SetSystemMode(dbConn, mode); err != nil {
		log.Error().Err(err).Msg("failed to set system mode pins correctly")
	}

	log.Info().
		Str("mode", string(mode)).
		Float64("buffer_temp", bufferTemp).
		Msg("Evaluating buffer tank and heat sources")

	// activate or deactivate heat sources if they should be and we can
	if sources.Primary != nil {
		EvaluateAndToggle(
			"primary",
			sources.Primary.Device,
			gpio.CurrentlyActive(sources.Primary.Pin),
			bufferTemp,
			mode,
			func() { device.ActivateHeatPump(sources.Primary, dbConn) },
			func() { device.DeactivateHeatPump(sources.Primary, dbConn) },
		)
	}

	if sources.Secondary != nil {
		EvaluateAndToggle(
			"secondary",
			sources.Secondary.Device,
			gpio.CurrentlyActive(sources.Secondary.Pin),
			bufferTemp,
			mode,
			func() { device.ActivateHeatPump(sources.Secondary, dbConn) },
			func() { device.DeactivateHeatPump(sources.Secondary, dbConn) },
		)
	}

	if sources.Tertiary != nil {
		EvaluateAndToggle(
			"tertiary",
			sources.Tertiary.Device,
			gpio.CurrentlyActive(sources.Tertiary.Pin),
			bufferTemp,
			mode,
			func() {
				device.ActivateBoiler(sources.Tertiary, dbConn)
				notifyBoilerStarted(mode, bufferTemp)
			},
			func() { device.DeactivateBoiler(sources.Tertiary, dbConn) },
		)
	}
}

// notifyBoilerStarted sends the early-warning notification when the backup boiler fires in heating
// mode. Observes only; the notification sender applies the 6-hour cooldown.
func notifyBoilerStarted(mode model.SystemMode, bufferTemp float64) {
	if mode != model.ModeHeating {
		return
	}
	notifications.Notify(notifications.BoilerStarted(bufferTemp))
}

func EvaluateAndToggle(
	role string,
	source model.Device,
	active bool,
	bufferTemp float64,
	mode model.SystemMode,
	activate func(),
	deactivate func(),
) {
	shouldToggle := EvaluateToggleSource(role, bufferTemp, active, &source, mode)

	if shouldToggle && active {
		log.Info().Str("device", source.Name).Msgf("Deactivating %s", role)
		deactivate()
	}
	if shouldToggle && !active {
		log.Info().Str("device", source.Name).Msgf("Activating %s", role)
		activate()
	}
}

func ShouldBeOn(bt float64, threshold float64, mode model.SystemMode) bool {
	switch mode {
	case model.ModeHeating:
		return bt < threshold
	case model.ModeCooling:
		return bt > threshold
	default:
		return false
	}
}

var EvaluateToggleSource = func(role string, bt float64, active bool, d *model.Device, mode model.SystemMode) bool {
	threshold := GetThreshold(role, mode, active)
	should := ShouldBeOn(bt, threshold, mode)

	log.Debug().
		Str("role", role).
		Float64("buffer_temp", bt).
		Float64("threshold", threshold).
		Str("mode", string(mode)).
		Bool("currently_active", active).
		Bool("should_be_on", should).
		Msg("Evaluating toggle condition")

	if should == active {
		return false
	}

	return device.CanToggle(d, time.Now())
}

func GetThreshold(role string, mode model.SystemMode, active bool) float64 {
	log.Debug().
		Str("role", role).
		Str("mode", string(mode)).
		Bool("active", active).
		Msg("Evaluating temperature threshold")

	if role != "primary" && role != "secondary" && role != "tertiary" {
		shutdown.ShutdownWithError(fmt.Errorf("invalid role definition: %s", role), "error setting temperature thresholds")
	}

	var (
		// activation and deactivation thresholds are overlapped by spread to prevent flapping
		baseHeat = env.Cfg.HeatingThreshold
		baseCool = env.Cfg.CoolingThreshold

		primaryHeatOn  = baseHeat
		primaryHeatOff = baseHeat + env.Cfg.Spread

		secondaryHeatOn  = baseHeat - env.Cfg.SecondaryMargin
		secondaryHeatOff = secondaryHeatOn + env.Cfg.Spread

		tertiaryHeatOn  = baseHeat - env.Cfg.TertiaryMargin
		tertiaryHeatOff = tertiaryHeatOn + env.Cfg.Spread

		primaryCoolOn  = baseCool
		primaryCoolOff = baseCool - env.Cfg.Spread

		secondaryCoolOn  = baseCool + env.Cfg.SecondaryMargin
		secondaryCoolOff = secondaryCoolOn - env.Cfg.Spread
	)

	switch mode {
	case model.ModeHeating:
		switch role {
		case "primary":
			if active {
				return primaryHeatOff
			}
			return primaryHeatOn
		case "secondary":
			if active {
				return secondaryHeatOff
			}
			return secondaryHeatOn
		case "tertiary":
			if active {
				return tertiaryHeatOff
			}
			return tertiaryHeatOn
		}
	case model.ModeCooling:
		switch role {
		case "primary":
			if active {
				return primaryCoolOff
			}
			return primaryCoolOn
		case "secondary":
			if active {
				return secondaryCoolOff
			}
			return secondaryCoolOn
		case "tertiary":
			shutdown.ShutdownWithError(fmt.Errorf("invalid tertiary in cooling mode"), "heat source list composition failure")
		}
	default: // return value does not matter for off or circulate
		return 0.0
	}

	// Should never be reached
	shutdown.ShutdownWithError(fmt.Errorf("unreachable path in getThreshold"), "threshold logical path error")
	return 0.0
}

func (r *SourceRefresher) RefreshSources(dbConn *sql.DB) HeatSources {
	var newPrimary *model.HeatPump
	var newSecondary *model.HeatPump
	var newTertiary *model.Boiler

	mode, err := db.GetSystemMode(dbConn)
	if err != nil {
		shutdown.ShutdownWithError(err, "Could not get system mode")
	}

	now := time.Now()
	sources := r.Provider.GetHeatSources(dbConn)

	// Power down any source in maintenance mode before deciding roles, regardless of system mode.
	deactivateOfflineSources(sources, dbConn)

	// The boiler has no role in cooling mode, so a boiler left running from heating would never be
	// evaluated again. Power it down here instead.
	deactivateBoilerInCooling(sources.Tertiary, mode, dbConn)

	primaryOnline := heatPumpOnline(sources.Primary)
	secondaryOnline := heatPumpOnline(sources.Secondary)
	tertiaryOnline := sources.Tertiary != nil && sources.Tertiary.Online

	offlineCool := !primaryOnline && !secondaryOnline && mode == model.ModeCooling
	offlineHeat := !primaryOnline && !secondaryOnline && !tertiaryOnline
	if offlineCool || offlineHeat {
		log.Warn().Msg("No eligible heat sources are online.")
	}

	if primaryOnline && secondaryOnline {
		if now.Sub(sources.Primary.LastRotated) > time.Duration(env.Cfg.RoleRotationMinutes)*time.Minute {
			log.Info().Msgf("Rotating heat pump primary from %s to %s", sources.Primary.Name, sources.Secondary.Name)
			newPrimary = sources.Secondary
			newSecondary = sources.Primary

			err = db.SwapPrimaryHeatPump(dbConn)
			if err != nil {
				log.Error().Err(err).Msg("Could not swap primary and secondary heatpumps")
			}
		} else {
			newPrimary = sources.Primary
			newSecondary = sources.Secondary
		}
	}

	if primaryOnline != secondaryOnline {
		if primaryOnline {
			newPrimary = sources.Primary
		} else {
			newPrimary = sources.Secondary
		}
		newSecondary = nil
	}

	if !primaryOnline && !secondaryOnline {
		newPrimary = nil
		newSecondary = nil
	}

	if mode == model.ModeCooling || !tertiaryOnline {
		newTertiary = nil
	} else {
		newTertiary = sources.Tertiary
	}

	return HeatSources{
		Primary:   newPrimary,
		Secondary: newSecondary,
		Tertiary:  newTertiary,
	}
}

// deactivateOfflineSources enforces maintenance mode for heat sources. A heat pump or boiler whose
// Online flag is false must never be energized, so if its pin is currently active it is forced off
// as soon as its minimum on time allows (device.CanToggle) - never before. Offline sources are
// then left out of the returned roles by RefreshSources, so once off they are never re-energized.
func deactivateOfflineSources(sources HeatSources, dbConn *sql.DB) {
	for _, hp := range []*model.HeatPump{sources.Primary, sources.Secondary} {
		if hp == nil || hp.Online || !gpio.CurrentlyActive(hp.Pin) {
			continue
		}
		if !device.CanToggle(&hp.Device, time.Now()) {
			log.Info().Str("device", hp.Name).Msg("Heat pump in maintenance mode is on - waiting for min on time before forcing off")
			continue
		}
		log.Info().Str("device", hp.Name).Msg("Heat pump in maintenance mode - forcing off")
		device.DeactivateHeatPump(hp, dbConn)
	}

	b := sources.Tertiary
	if b == nil || b.Online || !gpio.CurrentlyActive(b.Pin) {
		return
	}
	if !device.CanToggle(&b.Device, time.Now()) {
		log.Info().Str("device", b.Name).Msg("Boiler in maintenance mode is on - waiting for min on time before forcing off")
		return
	}
	log.Info().Str("device", b.Name).Msg("Boiler in maintenance mode - forcing off")
	device.DeactivateBoiler(b, dbConn)
}

// deactivateBoilerInCooling enforces that the boiler never runs in cooling mode. RefreshSources
// leaves the boiler out of the returned roles in cooling, so runBufferCycle never evaluates it; if
// its pin is still active (e.g. it fired in heating and the mode was then switched to cooling) it is
// forced off here as soon as its minimum on time allows (device.CanToggle) - never before. It never
// activates the boiler and never calls GetThreshold. Offline boilers are handled by
// deactivateOfflineSources.
func deactivateBoilerInCooling(b *model.Boiler, mode model.SystemMode, dbConn *sql.DB) {
	if mode != model.ModeCooling || b == nil || !b.Online || !gpio.CurrentlyActive(b.Pin) {
		return
	}
	if !device.CanToggle(&b.Device, time.Now()) {
		log.Info().Str("device", b.Name).Msg("Boiler is on in cooling mode - waiting for min on time before forcing off")
		return
	}
	log.Info().Str("device", b.Name).Msg("Boiler is on in cooling mode - forcing off")
	device.DeactivateBoiler(b, dbConn)
}

// heatPumpOnline reports whether a heat pump exists and is in service. A nil heat pump (e.g. no
// secondary configured) is treated the same as one in maintenance mode.
func heatPumpOnline(hp *model.HeatPump) bool {
	return hp != nil && hp.Online
}

var GetHeatSources = func(dbConn *sql.DB) HeatSources {
	var primary *model.HeatPump
	var secondary *model.HeatPump
	var tertiary *model.Boiler
	var foundPrimary bool

	hps, err := db.GetHeatPumps(dbConn)
	if err != nil {
		shutdown.ShutdownWithError(err, "Could not retrieve heat pumps from db")
	}

	// Identify primary and secondary heat pumps and check for duplication
	for i := range hps {
		hp := hps[i]
		if hp.IsPrimary {
			if foundPrimary {
				shutdown.ShutdownWithError(fmt.Errorf("multiple heat pumps marked as primary"), "state validation error")
			}
			foundPrimary = true
			primary = &hp
		} else {
			secondary = &hp
		}
	}
	if !foundPrimary {
		shutdown.ShutdownWithError(fmt.Errorf("no heat pumps marked as primary"), "state validation error")
	}

	boilers, err := db.GetBoilers(dbConn)
	if err != nil {
		shutdown.ShutdownWithError(err, "Could not retrieve boilers from db")
	}

	// The boiler is returned even when offline so RefreshSources can force it off if it is still
	// running; RefreshSources only assigns it the tertiary role when it is online.
	if len(boilers) > 0 {
		tertiary = &boilers[0]
	}

	return HeatSources{
		Primary:   primary,
		Secondary: secondary,
		Tertiary:  tertiary,
	}
}
