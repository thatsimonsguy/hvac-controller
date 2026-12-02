package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thatsimonsguy/hvac-controller/db"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
)

// systemModeCall runs a request against handleSystemMode and returns the status,
// the raw body and the decoded body as a generic map (so field presence is checked).
func systemModeCall(t *testing.T, server *Server, method, body string) (int, string, map[string]any) {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, "/api/system/mode", nil)
	} else {
		req = httptest.NewRequest(method, "/api/system/mode", bytes.NewBufferString(body))
	}
	w := httptest.NewRecorder()
	server.handleSystemMode(w, req)
	raw := w.Body.String()
	var m map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &m), "body: %s", raw)
	t.Logf("%s /api/system/mode %s -> %d %s", method, body, w.Code, raw)
	return w.Code, raw, m
}

func TestSystemModeResponseShapeNoOverride(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()
	database.SetMaxOpenConns(1)

	code, _, got := systemModeCall(t, server, http.MethodGet, "")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, map[string]any{"mode": "off", "buffer_temp": 0.0, "override_active": false}, got)

	code, _, got = systemModeCall(t, server, http.MethodPut, `{"mode":"heating"}`)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, map[string]any{"mode": "heating", "buffer_temp": 0.0, "override_active": false}, got)

	mode, err := db.GetSystemMode(database)
	require.NoError(t, err)
	assert.Equal(t, model.ModeHeating, mode)
}

func TestSystemModeDuringOverride(t *testing.T) {
	tests := []struct {
		name         string
		overrideMode model.SystemMode
		requested    string
	}{
		{"freeze protection (heating override)", model.ModeHeating, "off"},
		{"freeze protection, request cooling", model.ModeHeating, "cooling"},
		{"overheat protection (cooling override)", model.ModeCooling, "off"},
		{"overheat protection, request heating", model.ModeCooling, "heating"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, database := setupTestServer(t)
			defer database.Close()
			database.SetMaxOpenConns(1)

			// Seeded mode is "off"; failsafe takes over.
			require.NoError(t, db.SetSystemOverride(database, tt.overrideMode))

			code, _, got := systemModeCall(t, server, http.MethodGet, "")
			assert.Equal(t, http.StatusOK, code)
			assert.Equal(t, map[string]any{
				"mode": string(tt.overrideMode), "buffer_temp": 0.0,
				"override_active": true, "pending_mode": "off",
			}, got)

			code, _, got = systemModeCall(t, server, http.MethodPut, `{"mode":"`+tt.requested+`"}`)
			assert.Equal(t, http.StatusOK, code)
			assert.Equal(t, map[string]any{
				"mode": string(tt.overrideMode), "buffer_temp": 0.0,
				"override_active": true, "pending_mode": tt.requested,
			}, got)

			// Live mode untouched during the override.
			mode, err := db.GetSystemMode(database)
			require.NoError(t, err)
			assert.Equal(t, tt.overrideMode, mode)

			// GET reflects the pending request.
			_, _, got = systemModeCall(t, server, http.MethodGet, "")
			assert.Equal(t, tt.requested, got["pending_mode"])

			// When the failsafe clears, the requested mode is applied.
			require.NoError(t, db.ClearSystemOverride(database))
			_, _, got = systemModeCall(t, server, http.MethodGet, "")
			assert.Equal(t, map[string]any{"mode": tt.requested, "buffer_temp": 0.0, "override_active": false}, got)
		})
	}
}

func TestSetSystemModeInvalidDuringOverrideLeavesStateAlone(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()
	database.SetMaxOpenConns(1)
	require.NoError(t, db.SetSystemOverride(database, model.ModeHeating))

	req := httptest.NewRequest(http.MethodPut, "/api/system/mode", bytes.NewBufferString(`{"mode":"bogus"}`))
	w := httptest.NewRecorder()
	server.handleSystemMode(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)

	state, err := db.GetSystemModeState(database)
	require.NoError(t, err)
	assert.Equal(t, db.SystemModeState{Mode: model.ModeHeating, OverrideActive: true, PendingMode: model.ModeOff}, state)
}
