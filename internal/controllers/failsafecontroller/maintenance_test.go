package failsafecontroller

import (
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"

	"github.com/thatsimonsguy/hvac-controller/internal/device"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
)

func setupFailsafeTestDB(t *testing.T) *sql.DB {
	conn, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("failed to open in-memory DB: %v", err)
	}
	schema, err := os.ReadFile("../../../db/schema.sql")
	if err != nil {
		t.Fatalf("failed to read schema.sql: %v", err)
	}
	if _, err := conn.Exec(string(schema)); err != nil {
		t.Fatalf("failed to apply schema: %v", err)
	}
	return conn
}

func insertTestLoop(t *testing.T, dbConn *sql.DB, name, zoneID string, online bool) {
	_, err := dbConn.Exec(`INSERT INTO devices
	(name, pin_number, pin_active_high, min_on, min_off, online, last_changed, active_modes, device_type, role, zone_id)
	VALUES (?, 17, 0, 1, 1, ?, ?, '["heating"]', 'radiant_floor', 'distributor', ?)`,
		name, online, time.Now().Add(-time.Hour).Format(time.RFC3339), zoneID)
	assert.NoError(t, err)
}

func TestActivateZoneDistributionRadiantLoopMaintenance(t *testing.T) {
	origCanToggle := device.CanToggle
	origActivateLoop := device.ActivateRadiantLoop
	defer func() {
		device.CanToggle = origCanToggle
		device.ActivateRadiantLoop = origActivateLoop
	}()
	device.CanToggle = func(*model.Device, time.Time) bool { return true }

	t.Run("loop in maintenance is never energized by the failsafe", func(t *testing.T) {
		dbConn := setupFailsafeTestDB(t)
		defer dbConn.Close()
		insertTestLoop(t, dbConn, "basement_radiant_loop", "basement", false)

		activated := false
		device.ActivateRadiantLoop = func(*model.RadiantFloorLoop, *sql.DB) { activated = true }

		activateZoneDistribution(dbConn, "basement", model.ModeHeating)

		assert.False(t, activated, "an offline radiant loop must not be activated, even for a failsafe")
	})

	t.Run("online loop is energized for failsafe heating", func(t *testing.T) {
		dbConn := setupFailsafeTestDB(t)
		defer dbConn.Close()
		insertTestLoop(t, dbConn, "basement_radiant_loop", "basement", true)

		activated := false
		device.ActivateRadiantLoop = func(*model.RadiantFloorLoop, *sql.DB) { activated = true }

		activateZoneDistribution(dbConn, "basement", model.ModeHeating)

		assert.True(t, activated)
	})
}
