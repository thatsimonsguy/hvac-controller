package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thatsimonsguy/hvac-controller/db"
	"github.com/thatsimonsguy/hvac-controller/internal/model"
	"github.com/thatsimonsguy/hvac-controller/internal/notifications"
)

func TestMaintenanceInfoNotifications(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()
	seedAirHandler(t, database, "main_floor_air_handler", "zone1", true)
	rec := &notifications.Recorder{}
	defer notifications.SetNotifier(rec)()

	put := func(path, body string) int {
		req := httptest.NewRequest(http.MethodPut, path, bytes.NewBufferString(body))
		w := httptest.NewRecorder()
		server.handleDeviceOperations(w, req)
		return w.Code
	}

	require.Equal(t, http.StatusOK, put("/api/devices/main_floor_air_handler/maintenance", `{"maintenance":true}`))
	require.Equal(t, http.StatusOK, put("/api/devices/main_floor_air_handler/maintenance", `{"maintenance":false}`))
	require.Equal(t, http.StatusNotFound, put("/api/devices/nope/maintenance", `{"maintenance":true}`))

	evs := rec.Events()
	require.Len(t, evs, 2, "failed requests send nothing")
	assert.Equal(t, notifications.ClassInfo, evs[0].Class)
	assert.Equal(t, "HVAC: Main floor air handler in maintenance", evs[0].Title)
	assert.Equal(t, "Main floor air handler has been taken out of service and will stay off until maintenance mode is turned off.", evs[0].Message)
	assert.Equal(t, notifications.ClassInfo, evs[1].Class)
	assert.Equal(t, "HVAC: Main floor air handler back in service", evs[1].Title)
}

func TestSystemModeInfoNotifications(t *testing.T) {
	server, database := setupTestServer(t)
	defer database.Close()
	database.SetMaxOpenConns(1)
	rec := &notifications.Recorder{}
	defer notifications.SetNotifier(rec)()

	// off -> heating: changed.
	code, _, _ := systemModeCall(t, server, http.MethodPut, `{"mode":"heating"}`)
	require.Equal(t, http.StatusOK, code)
	// heating -> heating: no change, no message.
	code, _, _ = systemModeCall(t, server, http.MethodPut, `{"mode":"heating"}`)
	require.Equal(t, http.StatusOK, code)
	// invalid: nothing.
	code, _, _ = systemModeCall(t, server, http.MethodPut, `{"mode":"bogus"}`)
	require.Equal(t, http.StatusBadRequest, code)

	evs := rec.Events()
	require.Len(t, evs, 1)
	assert.Equal(t, notifications.ClassInfo, evs[0].Class)
	assert.Equal(t, "HVAC: System set to heating", evs[0].Title)
	assert.Equal(t, "The system has been switched to heating mode.", evs[0].Message)

	// During freeze protection a request is deferred.
	require.NoError(t, db.SetSystemOverride(database, model.ModeHeating))
	code, _, _ = systemModeCall(t, server, http.MethodPut, `{"mode":"cooling"}`)
	require.Equal(t, http.StatusOK, code)
	evs = rec.Events()
	require.Len(t, evs, 2)
	assert.Equal(t, notifications.ClassInfo, evs[1].Class)
	assert.Equal(t, "HVAC: Mode change on hold", evs[1].Title)
	assert.Equal(t, "The system was asked to switch to cooling mode, but freeze protection is running. It will do so once that ends.", evs[1].Message)
}
