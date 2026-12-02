package notifications

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/thatsimonsguy/hvac-controller/internal/model"
)

// Event keys and cooldowns. Everything a homeowner reads is built here so the wording lives in one
// place: a short "HVAC:" title, one or two plain sentences, whole degrees Fahrenheit.
const (
	KeyFailsafe         = "failsafe"
	KeyBoilerStarted    = "boiler.started"
	KeyUnexpectedReboot = "controller.unexpected_restart"
	KeyStarted          = "controller.started"
	KeyPinsCorrected    = "controller.pins_corrected"
	KeySystemMode       = "system.mode"

	FailsafeCooldown = time.Hour
	SensorCooldown   = time.Hour
	BoilerCooldown   = 6 * time.Hour
	ZoneLagCooldown  = 3 * time.Hour
)

// SensorKey is the event key for a sensor failure in a zone (or "buffer_tank").
func SensorKey(zoneID string) string { return "sensor." + zoneID }

// ZoneLagKey is the event key for a zone not reaching its set point.
func ZoneLagKey(zoneID string) string { return "zonelag." + zoneID }

// MaintenanceKey is the event key for a device maintenance change.
func MaintenanceKey(device string) string { return "maintenance." + device }

// Degrees formats a temperature as whole degrees Fahrenheit, e.g. "48°F".
func Degrees(t float64) string {
	return fmt.Sprintf("%d°F", int(math.Round(t)))
}

// degreeSpan formats a temperature difference; whole if it is whole, else one decimal.
func degreeSpan(d float64) string {
	if d == math.Trunc(d) {
		return fmt.Sprintf("%d°F", int(d))
	}
	return fmt.Sprintf("%.1f°F", d)
}

// modePhrase describes a system mode for a homeowner.
func modePhrase(m model.SystemMode) string {
	switch m {
	case model.ModeHeating:
		return "heating mode"
	case model.ModeCooling:
		return "cooling mode"
	case model.ModeCirculate:
		return "fan-only mode"
	case model.ModeOff:
		return "off"
	default:
		return string(m)
	}
}

// returnedPhrase says what the system went back to after an override.
func returnedPhrase(m model.SystemMode) string {
	if m == model.ModeOff {
		return "The system has gone back to off, as it was set before."
	}
	return fmt.Sprintf("The system has gone back to %s.", modePhrase(m))
}

// modeWord is a bare mode name: "heating", "cooling", "fan-only", "off".
func modeWord(m model.SystemMode) string {
	if m == model.ModeCirculate {
		return "fan-only"
	}
	return string(m)
}

// modeRequest phrases a requested mode change: "turn off" or "switch to heating mode".
func modeRequest(m model.SystemMode) string {
	if m == model.ModeOff {
		return "turn off"
	}
	return "switch to " + modePhrase(m)
}

func protectionName(overrideMode model.SystemMode) string {
	switch overrideMode {
	case model.ModeHeating:
		return "Freeze protection"
	case model.ModeCooling:
		return "Overheat protection"
	default:
		return "Safety override"
	}
}

// DeviceLabel turns a device name like "heat_pump_A" into "Heat pump A".
func DeviceLabel(name string) string {
	s := strings.TrimSpace(strings.ReplaceAll(name, "_", " "))
	if s == "" {
		return name
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ---- critical ----

// FailsafeStarted: the failsafe forced heating (freeze protection) or cooling (overheat protection).
func FailsafeStarted(overrideMode model.SystemMode, zoneLabel string, temp float64) Event {
	var msg string
	switch overrideMode {
	case model.ModeHeating:
		msg = fmt.Sprintf("%s has dropped to %s, so freeze protection has taken over and is forcing the heat on.", zoneLabel, Degrees(temp))
	case model.ModeCooling:
		msg = fmt.Sprintf("%s has climbed to %s, so overheat protection has taken over and is forcing the cooling on.", zoneLabel, Degrees(temp))
	default:
		msg = fmt.Sprintf("%s is at %s, so a safety override has taken over.", zoneLabel, Degrees(temp))
	}
	return Event{
		Key:      KeyFailsafe,
		Class:    ClassCritical,
		Title:    "HVAC: " + protectionName(overrideMode) + " on",
		Message:  msg + " Your normal settings are on hold until it ends.",
		Cooldown: FailsafeCooldown,
	}
}

// FailsafeEnded: the override cleared and the system went back to returnedTo.
func FailsafeEnded(overrideMode, returnedTo model.SystemMode) Event {
	return Event{
		Key:      KeyFailsafe + ".resolved",
		Class:    ClassResolved,
		Title:    "HVAC: " + protectionName(overrideMode) + " off",
		Message:  fmt.Sprintf("All rooms are back in a safe range. %s", returnedPhrase(returnedTo)),
		Resolves: KeyFailsafe,
	}
}

// SensorFailed: a zone sensor (or the buffer tank sensor) was disabled after repeated bad readings.
func SensorFailed(zoneID, zoneLabel string, lastGood float64) Event {
	if zoneID == "buffer_tank" {
		return Event{
			Key:   SensorKey(zoneID),
			Class: ClassCritical,
			Title: "HVAC: SYSTEM SHUT DOWN - tank sensor failed",
			Message: "The buffer tank temperature sensor stopped giving good readings, so the controller turned off " +
				"all heating and cooling and shut itself down. The house has no heat or cooling until someone fixes it and restarts the controller.",
			Cooldown: SensorCooldown,
		}
	}
	return Event{
		Key:   SensorKey(zoneID),
		Class: ClassCritical,
		Title: fmt.Sprintf("HVAC: %s sensor failed", zoneLabel),
		Message: fmt.Sprintf("The %s temperature sensor is giving bad readings, so heating and cooling for %s are paused until it recovers. Its last good reading was %s.",
			zoneLabel, zoneLabel, Degrees(lastGood)),
		Cooldown: SensorCooldown,
	}
}

// SensorRecovered: a disabled sensor is reading normally again.
func SensorRecovered(zoneID, zoneLabel string, temp float64) Event {
	msg := fmt.Sprintf("The %s temperature sensor is reading normally again (%s), and heating and cooling for %s have resumed.",
		zoneLabel, Degrees(temp), zoneLabel)
	if zoneID == "buffer_tank" {
		msg = fmt.Sprintf("The buffer tank temperature sensor is reading normally again (%s).", Degrees(temp))
	}
	return Event{
		Key:      SensorKey(zoneID) + ".resolved",
		Class:    ClassResolved,
		Title:    fmt.Sprintf("HVAC: %s sensor recovered", zoneLabel),
		Message:  msg,
		Resolves: SensorKey(zoneID),
	}
}

// BoilerStarted: the backup boiler fired in heating mode.
func BoilerStarted(bufferTemp float64) Event {
	return Event{
		Key:   KeyBoilerStarted,
		Class: ClassCritical,
		Title: "HVAC: Backup boiler turned on",
		Message: fmt.Sprintf("The heat pumps are down or not keeping up, so the backup boiler has started. The buffer tank is at %s. Worth checking the heat pumps.",
			Degrees(bufferTemp)),
		Cooldown: BoilerCooldown,
	}
}

// ZoneLagging: a zone has been well short of its set point for a long time and is not improving.
func ZoneLagging(zoneID, zoneLabel string, mode model.SystemMode, temp, setpoint, margin float64, window time.Duration) Event {
	mins := int(window.Minutes())
	var title, msg string
	if mode == model.ModeCooling {
		title = fmt.Sprintf("HVAC: %s not cooling down", zoneLabel)
		msg = fmt.Sprintf("%s has been at least %s above its %s set point for %d minutes and is not cooling down (now %s). The cooling may need attention.",
			zoneLabel, degreeSpan(margin), Degrees(setpoint), mins, Degrees(temp))
	} else {
		title = fmt.Sprintf("HVAC: %s not warming up", zoneLabel)
		msg = fmt.Sprintf("%s has been at least %s below its %s set point for %d minutes and is not warming up (now %s). The heating may need attention.",
			zoneLabel, degreeSpan(margin), Degrees(setpoint), mins, Degrees(temp))
	}
	return Event{Key: ZoneLagKey(zoneID), Class: ClassCritical, Title: title, Message: msg, Cooldown: ZoneLagCooldown}
}

// ZoneLagResolved: the zone is back within the margin of its set point.
func ZoneLagResolved(zoneID, zoneLabel string, temp, setpoint, margin float64) Event {
	return Event{
		Key:      ZoneLagKey(zoneID) + ".resolved",
		Class:    ClassResolved,
		Title:    fmt.Sprintf("HVAC: %s back on track", zoneLabel),
		Message:  fmt.Sprintf("%s is now %s, within %s of its %s set point.", zoneLabel, Degrees(temp), degreeSpan(margin), Degrees(setpoint)),
		Resolves: ZoneLagKey(zoneID),
	}
}

// UnexpectedRestart: the previous run did not shut down cleanly.
func UnexpectedRestart() Event {
	return Event{
		Key:   KeyUnexpectedReboot,
		Class: ClassCritical,
		Title: "HVAC: Controller restarted unexpectedly",
		Message: "The controller restarted after an unexpected exit and is running again. " +
			"If this keeps happening, it needs a look (repeats within an hour are not reported).",
	}
}

// ---- info ----

// ControllerStarted: a normal start after a clean shutdown.
func ControllerStarted() Event {
	return Event{Key: KeyStarted, Class: ClassInfo, Title: "HVAC: Controller started", Message: "The HVAC controller started normally."}
}

// PinsCorrected: at startup some relays were in the wrong state and were corrected.
func PinsCorrected(n int) Event {
	what := fmt.Sprintf("%d relays were in the wrong position and have been set back to where they belong.", n)
	if n == 1 {
		what = "1 relay was in the wrong position and has been set back to where it belongs."
	}
	return Event{
		Key:     KeyPinsCorrected,
		Class:   ClassInfo,
		Title:   "HVAC: Relays reset at startup",
		Message: "When the controller started, " + what,
	}
}

// DeviceMaintenance: a device was put into (on=true) or taken out of maintenance.
func DeviceMaintenance(device string, on bool) Event {
	label := DeviceLabel(device)
	ev := Event{Key: MaintenanceKey(device), Class: ClassInfo}
	if on {
		ev.Title = fmt.Sprintf("HVAC: %s in maintenance", label)
		ev.Message = fmt.Sprintf("%s has been taken out of service and will stay off until maintenance mode is turned off.", label)
	} else {
		ev.Title = fmt.Sprintf("HVAC: %s back in service", label)
		ev.Message = fmt.Sprintf("%s has been returned to service and will run normally again.", label)
	}
	return ev
}

// SystemModeChanged: the system mode was changed.
func SystemModeChanged(mode model.SystemMode) Event {
	return Event{
		Key:     KeySystemMode,
		Class:   ClassInfo,
		Title:   fmt.Sprintf("HVAC: System set to %s", modeWord(mode)),
		Message: fmt.Sprintf("The system has been switched to %s.", modePhrase(mode)),
	}
}

// SystemModeDeferred: a mode change was requested while a safety override is running.
func SystemModeDeferred(requested, overrideMode model.SystemMode) Event {
	return Event{
		Key:   KeySystemMode,
		Class: ClassInfo,
		Title: "HVAC: Mode change on hold",
		Message: fmt.Sprintf("The system was asked to %s, but %s is running. It will do so once that ends.",
			modeRequest(requested), strings.ToLower(protectionName(overrideMode))),
	}
}
