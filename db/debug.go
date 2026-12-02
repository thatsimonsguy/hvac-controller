package db

import (
	"database/sql"

	"github.com/rs/zerolog/log"

	"github.com/thatsimonsguy/hvac-controller/internal/model"
)

func SetSystemModeCLI(dbPath, mode string) error {
	dbConn, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		return err
	}
	defer dbConn.Close()
	deferred, err := RequestSystemMode(dbConn, model.SystemMode(mode))
	if err != nil {
		return err
	}
	if deferred {
		log.Info().Str("requested_mode", mode).Msg("Failsafe override active - system mode request deferred until override clears")
	}
	return nil
}

func SetZoneModeCLI(dbPath, zoneID, mode string) error {
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	return UpdateZoneMode(db, zoneID, model.SystemMode(mode))
}

func SetZoneSetpointCLI(dbPath, zoneID string, setpoint float64) error {
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	return UpdateZoneSetpoint(db, zoneID, setpoint)
}

// SetDeviceOnlineCLI toggles a device's maintenance-mode flag by device name.
// online=false takes the device out of service (maintenance mode); online=true restores it.
func SetDeviceOnlineCLI(dbPath, deviceName string, online bool) error {
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	return SetDeviceOnlineByName(db, deviceName, online)
}
