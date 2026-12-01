package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thatsimonsguy/hvac-controller/db"
	"github.com/thatsimonsguy/hvac-controller/internal/config"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
	"github.com/thatsimonsguy/hvac-controller/internal/temperature"
)

func setupTestDB(t *testing.T) *sql.DB {
	// Create in-memory SQLite database for testing
	database, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)

	// Apply schema
	schemaSQL := `
		CREATE TABLE system (
			id INTEGER PRIMARY KEY,
			system_mode TEXT NOT NULL,
			main_power_pin_number INTEGER NOT NULL,
			main_power_pin_active_high BOOLEAN NOT NULL,
			temp_sensor_bus_pin INTEGER,
			override_active BOOLEAN DEFAULT FALSE,
			prior_system_mode TEXT DEFAULT NULL
		);

		CREATE TABLE zones (
			id TEXT PRIMARY KEY,
			label TEXT NOT NULL,
			setpoint REAL NOT NULL,
			mode TEXT NOT NULL,
			capabilities TEXT NOT NULL,
			sensor_id TEXT NOT NULL
		);

		CREATE TABLE sensors (
			id TEXT PRIMARY KEY,
			bus TEXT NOT NULL
		);

		CREATE TABLE devices (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			pin_number INTEGER NOT NULL,
			pin_active_high BOOLEAN NOT NULL,
			min_on INTEGER NOT NULL,
			min_off INTEGER NOT NULL,
			online BOOLEAN NOT NULL,
			last_changed TEXT,
			active_modes TEXT NOT NULL,
			device_type TEXT NOT NULL,
			role TEXT,
			zone_id TEXT,
			mode_pin_number INTEGER,
			mode_pin_active_high BOOLEAN,
			is_primary BOOLEAN DEFAULT FALSE,
			last_rotated TEXT,
			circ_pump_pin_number INTEGER,
			circ_pump_pin_active_high BOOLEAN
		);
	`
	_, err = database.Exec(schemaSQL)
	require.NoError(t, err)

	// Seed test data
	_, err = database.Exec(`INSERT INTO system (id, system_mode, main_power_pin_number, main_power_pin_active_high, temp_sensor_bus_pin, override_active, prior_system_mode) 
		VALUES (1, 'off', 25, TRUE, 4, FALSE, NULL)`)
	require.NoError(t, err)

	_, err = database.Exec(`INSERT INTO sensors (id, bus) VALUES ('test_sensor_1', '/sys/bus/w1/devices/test1/temperature')`)
	require.NoError(t, err)

	_, err = database.Exec(`INSERT INTO sensors (id, bus) VALUES ('test_sensor_2', '/sys/bus/w1/devices/test2/temperature')`)
	require.NoError(t, err)

	_, err = database.Exec(`INSERT INTO zones (id, label, setpoint, mode, capabilities, sensor_id) 
		VALUES ('zone1', 'Living Room', 72.0, 'off', '["heating","cooling"]', 'test_sensor_1')`)
	require.NoError(t, err)

	_, err = database.Exec(`INSERT INTO zones (id, label, setpoint, mode, capabilities, sensor_id) 
		VALUES ('zone2', 'Bedroom', 68.0, 'heating', '["heating"]', 'test_sensor_2')`)
	require.NoError(t, err)

	return database
}

func setupTestServer(t *testing.T) (*Server, *sql.DB) {
	database := setupTestDB(t)
	
	// Create a mock temperature service and config
	cfg := &config.Config{
		PollIntervalSeconds: 30,
		ZoneMinTemp:         50.0,
		ZoneMaxTemp:         95.0,
	}
	// Use the test constructor so we don't depend on the global env.Cfg (nil in unit tests).
	tempService := temperature.NewServiceForTest(database, cfg.PollIntervalSeconds, &temperature.TestDeps{})

	server := NewServer(database, tempService, cfg)
	return server, database
}

func TestGetSystemMode(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/system/mode", nil)
	w := httptest.NewRecorder()

	server.handleSystemMode(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	
	var response SystemModeResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)
	assert.Equal(t, "off", response.Mode)
	// Buffer temp will be 0 since there's no temperature service data in test
	assert.Equal(t, 0.0, response.BufferTemp)
}

func TestSetSystemMode(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	tests := []struct {
		name           string
		mode           string
		expectedStatus int
		expectedMode   string
	}{
		{"valid heating mode", "heating", http.StatusOK, "heating"},
		{"valid cooling mode", "cooling", http.StatusOK, "cooling"},
		{"valid circulate mode", "circulate", http.StatusOK, "circulate"},
		{"valid off mode", "off", http.StatusOK, "off"},
		{"invalid mode", "invalid", http.StatusBadRequest, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqBody := SystemModeRequest{Mode: tt.mode}
			reqJSON, _ := json.Marshal(reqBody)
			
			req := httptest.NewRequest(http.MethodPut, "/api/system/mode", bytes.NewBuffer(reqJSON))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			server.handleSystemMode(w, req)

			assert.Equal(t, tt.expectedStatus, w.Code)

			if tt.expectedStatus == http.StatusOK {
				// Verify the mode was actually updated in the database
				actualMode, err := db.GetSystemMode(database)
				require.NoError(t, err)
				assert.Equal(t, model.SystemMode(tt.expectedMode), actualMode)
			}
		})
	}
}

func TestSetSystemModeInvalidJSON(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	req := httptest.NewRequest(http.MethodPut, "/api/system/mode", bytes.NewBufferString("invalid json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	server.handleSystemMode(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	
	var response ErrorResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)
	assert.Equal(t, "Invalid JSON payload", response.Error)
}

func TestGetZones(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/zones", nil)
	w := httptest.NewRecorder()

	server.handleZones(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	
	var response []ZoneResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)
	require.Len(t, response, 2)
	
	// Check first zone
	assert.Equal(t, "zone1", response[0].ID)
	assert.Equal(t, "Living Room", response[0].Label)
	assert.Equal(t, 72.0, response[0].Setpoint)
	assert.Equal(t, "off", response[0].Mode)
	
	// Check second zone
	assert.Equal(t, "zone2", response[1].ID)
	assert.Equal(t, "Bedroom", response[1].Label)
	assert.Equal(t, 68.0, response[1].Setpoint)
	assert.Equal(t, "heating", response[1].Mode)
}

func TestGetZone(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/zones/zone1", nil)
	w := httptest.NewRecorder()

	server.handleZoneOperations(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	
	var response ZoneResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)
	
	assert.Equal(t, "zone1", response.ID)
	assert.Equal(t, "Living Room", response.Label)
	assert.Equal(t, 72.0, response.Setpoint)
	assert.Equal(t, "off", response.Mode)
}

func TestGetZoneNotFound(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/zones/nonexistent", nil)
	w := httptest.NewRecorder()

	server.handleZoneOperations(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	
	var response ErrorResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)
	assert.Equal(t, "Zone not found", response.Error)
}

func TestSetZoneMode(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	tests := []struct {
		name           string
		zoneID         string
		mode           string
		expectedStatus int
	}{
		{"valid mode for existing zone", "zone1", "heating", http.StatusOK},
		{"invalid mode", "zone1", "invalid", http.StatusBadRequest},
		{"nonexistent zone", "nonexistent", "heating", http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqBody := ZoneModeRequest{Mode: tt.mode}
			reqJSON, _ := json.Marshal(reqBody)
			
			req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/zones/%s/mode", tt.zoneID), bytes.NewBuffer(reqJSON))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			server.handleZoneOperations(w, req)

			assert.Equal(t, tt.expectedStatus, w.Code)

			if tt.expectedStatus == http.StatusOK {
				// Verify the mode was actually updated in the database
				zone, err := db.GetZoneByID(database, tt.zoneID)
				require.NoError(t, err)
				assert.Equal(t, model.SystemMode(tt.mode), zone.Mode)
			}
		})
	}
}

func TestSetZoneSetpoint(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	tests := []struct {
		name           string
		zoneID         string
		setpoint       float64
		expectedStatus int
	}{
		{"valid setpoint for existing zone", "zone1", 74.5, http.StatusOK},
		{"setpoint too low", "zone1", 40.0, http.StatusBadRequest},
		{"setpoint too high", "zone1", 100.0, http.StatusBadRequest},
		{"nonexistent zone", "nonexistent", 72.0, http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqBody := ZoneSetpointRequest{Setpoint: tt.setpoint}
			reqJSON, _ := json.Marshal(reqBody)
			
			req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/zones/%s/setpoint", tt.zoneID), bytes.NewBuffer(reqJSON))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			server.handleZoneOperations(w, req)

			assert.Equal(t, tt.expectedStatus, w.Code)

			if tt.expectedStatus == http.StatusOK {
				// Verify the setpoint was actually updated in the database
				zone, err := db.GetZoneByID(database, tt.zoneID)
				require.NoError(t, err)
				assert.Equal(t, tt.setpoint, zone.Setpoint)
			}
		})
	}
}

func TestMethodNotAllowed(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	tests := []struct {
		name   string
		method string
		path   string
	}{
		{"POST to system mode", http.MethodPost, "/api/system/mode"},
		{"DELETE to system mode", http.MethodDelete, "/api/system/mode"},
		{"POST to zones", http.MethodPost, "/api/zones"},
		{"DELETE to zone", http.MethodDelete, "/api/zones/zone1"},
		{"GET to zone mode", http.MethodGet, "/api/zones/zone1/mode"},
		{"POST to zone setpoint", http.MethodPost, "/api/zones/zone1/setpoint"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()

			if tt.path == "/api/system/mode" {
				server.handleSystemMode(w, req)
			} else if tt.path == "/api/zones" {
				server.handleZones(w, req)
			} else {
				server.handleZoneOperations(w, req)
			}

			assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
		})
	}
}

func TestInvalidPaths(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	tests := []struct {
		name           string
		path           string
		expectedStatus int
	}{
		{"zone without ID", "/api/zones/", http.StatusNotFound},
		{"unknown zone operation", "/api/zones/zone1/unknown", http.StatusNotFound},
		{"too many path segments", "/api/zones/zone1/mode/extra", http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, tt.path, nil)
			w := httptest.NewRecorder()

			server.handleZoneOperations(w, req)

			assert.Equal(t, tt.expectedStatus, w.Code)
		})
	}
}

func seedAirHandler(t *testing.T, database *sql.DB, name, zoneID string, online bool) {
	_, err := database.Exec(`INSERT INTO devices
		(name, pin_number, pin_active_high, min_on, min_off, online, active_modes, device_type, zone_id)
		VALUES (?, 5, 1, 180, 60, ?, '["heating","cooling","fan"]', 'air_handler', ?)`,
		name, online, zoneID)
	require.NoError(t, err)
}

func deviceOnline(t *testing.T, database *sql.DB, name string) bool {
	var online bool
	require.NoError(t, database.QueryRow(`SELECT online FROM devices WHERE name = ?`, name).Scan(&online))
	return online
}

func TestGetDevices(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	seedAirHandler(t, database, "main_floor_air_handler", "zone1", true)
	seedAirHandler(t, database, "basement_air_handler", "zone2", false)

	req := httptest.NewRequest(http.MethodGet, "/api/devices", nil)
	w := httptest.NewRecorder()

	server.handleDevices(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var response []DeviceResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Len(t, response, 2)

	byName := map[string]DeviceResponse{}
	for _, d := range response {
		byName[d.Name] = d
	}

	assert.True(t, byName["main_floor_air_handler"].Online)
	assert.False(t, byName["main_floor_air_handler"].Maintenance)
	assert.Equal(t, "air_handler", byName["main_floor_air_handler"].Type)
	assert.Equal(t, "zone1", byName["main_floor_air_handler"].Zone)

	assert.False(t, byName["basement_air_handler"].Online)
	assert.True(t, byName["basement_air_handler"].Maintenance)
}

func TestSetDeviceMaintenance(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	seedAirHandler(t, database, "main_floor_air_handler", "zone1", true)

	tests := []struct {
		name           string
		device         string
		maintenance    bool
		expectedStatus int
		expectOnline   bool // only checked when expectedStatus == 200
	}{
		{"enter maintenance", "main_floor_air_handler", true, http.StatusOK, false},
		{"exit maintenance", "main_floor_air_handler", false, http.StatusOK, true},
		{"unknown device", "does_not_exist", true, http.StatusNotFound, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqBody := DeviceMaintenanceRequest{Maintenance: tt.maintenance}
			reqJSON, _ := json.Marshal(reqBody)

			req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/devices/%s/maintenance", tt.device), bytes.NewBuffer(reqJSON))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			server.handleDeviceOperations(w, req)

			assert.Equal(t, tt.expectedStatus, w.Code)
			if tt.expectedStatus == http.StatusOK {
				assert.Equal(t, tt.expectOnline, deviceOnline(t, database, tt.device))
			}
		})
	}
}

func TestDeviceOperationsMethodAndPath(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()

	seedAirHandler(t, database, "main_floor_air_handler", "zone1", true)

	tests := []struct {
		name           string
		method         string
		path           string
		expectedStatus int
	}{
		{"POST to devices list", http.MethodPost, "/api/devices", http.StatusMethodNotAllowed},
		{"GET on maintenance", http.MethodGet, "/api/devices/main_floor_air_handler/maintenance", http.StatusMethodNotAllowed},
		{"unknown device operation", http.MethodPut, "/api/devices/main_floor_air_handler/unknown", http.StatusNotFound},
		{"device name required", http.MethodPut, "/api/devices/", http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()

			if tt.path == "/api/devices" {
				server.handleDevices(w, req)
			} else {
				server.handleDeviceOperations(w, req)
			}

			assert.Equal(t, tt.expectedStatus, w.Code)
		})
	}
}

func TestIsValidSystemMode(t *testing.T) {
	tests := []struct {
		mode  model.SystemMode
		valid bool
	}{
		{model.ModeOff, true},
		{model.ModeHeating, true},
		{model.ModeCooling, true},
		{model.ModeCirculate, true},
		{model.SystemMode("invalid"), false},
		{model.SystemMode(""), false},
	}

	for _, tt := range tests {
		t.Run(string(tt.mode), func(t *testing.T) {
			assert.Equal(t, tt.valid, isValidSystemMode(tt.mode))
		})
	}
}
func setupZoneLimitsTestServer(t *testing.T) (*Server, *sql.DB) {
	database := setupTestDB(t)
	min, max := 50.0, 70.0
	cfg := &config.Config{
		PollIntervalSeconds: 30,
		ZoneMinTemp:         60.0,
		ZoneMaxTemp:         85.0,
		Zones: []model.Zone{
			{ID: "zone2", MinTemp: &min, MaxTemp: &max}, // per-zone limits, like the garage
		},
	}
	tempService := temperature.NewServiceForTest(database, cfg.PollIntervalSeconds, &temperature.TestDeps{})
	return NewServer(database, tempService, cfg), database
}

func TestSetZoneSetpointPerZoneLimits(t *testing.T) {
	server, database := setupZoneLimitsTestServer(t)
	defer database.Close()

	tests := []struct {
		name           string
		zoneID         string
		setpoint       float64
		expectedStatus int
		expectedError  string
	}{
		{"per-zone: below global min but inside zone range", "zone2", 55.0, http.StatusOK, ""},
		{"per-zone: at zone min", "zone2", 50.0, http.StatusOK, ""},
		{"per-zone: at zone max", "zone2", 70.0, http.StatusOK, ""},
		{"per-zone: below zone min", "zone2", 49.5, http.StatusBadRequest, "Invalid setpoint. Must be between 50.0°F and 70.0°F"},
		{"per-zone: above zone max though inside global", "zone2", 72.0, http.StatusBadRequest, "Invalid setpoint. Must be between 50.0°F and 70.0°F"},
		{"global: zone without limits rejects 55", "zone1", 55.0, http.StatusBadRequest, "Invalid setpoint. Must be between 60.0°F and 85.0°F"},
		{"global: zone without limits accepts 72", "zone1", 72.0, http.StatusOK, ""},
		{"unknown zone uses global range then 404s", "nonexistent", 72.0, http.StatusNotFound, "Zone not found"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqJSON, _ := json.Marshal(ZoneSetpointRequest{Setpoint: tt.setpoint})
			req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/zones/%s/setpoint", tt.zoneID), bytes.NewBuffer(reqJSON))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			server.handleZoneOperations(w, req)

			assert.Equal(t, tt.expectedStatus, w.Code)
			if tt.expectedStatus == http.StatusOK {
				zone, err := db.GetZoneByID(database, tt.zoneID)
				require.NoError(t, err)
				assert.Equal(t, tt.setpoint, zone.Setpoint)
			} else {
				var response ErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
				assert.Equal(t, tt.expectedError, response.Error)
			}
		})
	}
}

func TestZoneResponsesIncludeSetpointLimits(t *testing.T) {
	server, database := setupZoneLimitsTestServer(t)
	defer database.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/zones", nil)
	w := httptest.NewRecorder()
	server.handleZones(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var zones []map[string]interface{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &zones))
	require.Len(t, zones, 2)
	// existing fields are still present alongside the new ones
	for _, z := range zones {
		for _, key := range []string{"id", "label", "setpoint", "mode", "current_temp", "capabilities", "min_setpoint", "max_setpoint"} {
			assert.Contains(t, z, key)
		}
	}
	assert.Equal(t, "zone1", zones[0]["id"])
	assert.Equal(t, 60.0, zones[0]["min_setpoint"])
	assert.Equal(t, 85.0, zones[0]["max_setpoint"])
	assert.Equal(t, "zone2", zones[1]["id"])
	assert.Equal(t, 50.0, zones[1]["min_setpoint"])
	assert.Equal(t, 70.0, zones[1]["max_setpoint"])

	req = httptest.NewRequest(http.MethodGet, "/api/zones/zone2", nil)
	w = httptest.NewRecorder()
	server.handleZoneOperations(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var zone ZoneResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &zone))
	assert.Equal(t, "zone2", zone.ID)
	assert.Equal(t, 68.0, zone.Setpoint)
	assert.Equal(t, 50.0, zone.MinSetpoint)
	assert.Equal(t, 70.0, zone.MaxSetpoint)
}
