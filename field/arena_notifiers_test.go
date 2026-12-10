// Copyright Team 841. All Rights Reserved.

package field

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/team841/bioarena/model"
)

// The alerts are listed from the station where the laptop is plugged in, in station order, with the team that
// belongs at the target station named so the audience display can address it.
func TestCurrentStationAlerts(t *testing.T) {
	arena := setupTestArena(t)
	arena.AllianceStations["B2"].Team = &model.Team{Id: 1503}
	arena.AllianceStations["R1"].MoveToStation = "B2"
	arena.AllianceStations["B3"].TeamMismatch = true

	assert.Equal(
		t,
		[]StationAlert{
			{Station: "R1", Kind: "MoveToStation", Target: "B2", TeamId: 1503},
			{Station: "B3", Kind: "TeamMismatch"},
		},
		arena.currentStationAlerts(),
	)
}

// A bypassed or stopped station needs nobody to act on it, so its alerts are hidden, as upstream does.
func TestCurrentStationAlertsHiddenWhileBypassedOrStopped(t *testing.T) {
	arena := setupTestArena(t)
	for _, station := range []string{"R1", "R2", "R3"} {
		arena.AllianceStations[station].TeamMismatch = true
	}
	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.AllianceStations["R2"].EStop.Store(true)
	arena.AllianceStations["R3"].AStop.Store(true)

	assert.Empty(t, arena.currentStationAlerts())
}

// The snapshot is only replaced, and the notifier only fired, when the alerts change.
func TestNotifyStationAlertsIfChanged(t *testing.T) {
	arena := setupTestArena(t)

	arena.notifyStationAlertsIfChanged()
	first := arena.stationAlerts.Load()
	if assert.NotNil(t, first) {
		assert.Empty(t, *first)
	}

	arena.notifyStationAlertsIfChanged()
	assert.Same(t, first, arena.stationAlerts.Load(), "unchanged alerts were republished")

	arena.AllianceStations["R2"].TeamMismatch = true
	arena.notifyStationAlertsIfChanged()
	second := arena.stationAlerts.Load()
	assert.NotSame(t, first, second)
	assert.Equal(t, []StationAlert{{Station: "R2", Kind: "TeamMismatch"}}, *second)
}

// The audience display that receives this is unauthenticated, so the message must carry nothing but the
// alerts -- in particular no team's WPA key, which arenaStatus carries.
func TestStationAlertsMessageCarriesNoTeamKeys(t *testing.T) {
	arena := setupTestArena(t)
	arena.AllianceStations["B2"].Team = &model.Team{Id: 1503, WpaKey: "secretkey1503"}
	arena.AllianceStations["R1"].Team = &model.Team{Id: 2073, WpaKey: "secretkey2073"}
	arena.AllianceStations["R1"].MoveToStation = "B2"
	arena.notifyStationAlertsIfChanged()

	message, err := json.Marshal(arena.generateStationAlertsMessage())
	assert.Nil(t, err)
	assert.NotContains(t, string(message), "secretkey")
	assert.NotContains(t, string(message), "WpaKey")
	assert.Contains(t, string(message), `"TeamId":1503`)
}

// Before the arena loop has run, a connecting display still gets a well-formed empty list.
func TestStationAlertsMessageBeforeFirstUpdate(t *testing.T) {
	arena := setupTestArena(t)

	message, err := json.Marshal(arena.generateStationAlertsMessage())
	assert.Nil(t, err)
	assert.JSONEq(t, `{"Alerts":[]}`, string(message))
}

// A start error with no stations behind it becomes one banner, with the "cannot start match" preamble dropped,
// since the disabled Start button above it already says that.
func TestStartBlockersFieldWide(t *testing.T) {
	assert.Equal(t, []StartBlocker{}, startBlockers(nil))
	for message, want := range map[string]string{
		"cannot start match while an emergency stop is active at B2": "An emergency stop is active at B2",
		"cannot start match: AUTO winner is set to Counted but the Hub FUEL counter is OFFLINE": "AUTO winner is set " +
			"to Counted but the Hub FUEL counter is OFFLINE",
		"something else": "Something else",
	} {
		assert.Equal(t, []StartBlocker{{Reason: want}}, startBlockers(errors.New(message)))
	}
}

// Stations that are not ready get a banner each, so each can be matched to its card.
func TestStartBlockersPerStation(t *testing.T) {
	err := stationsNotReadyError{{Station: "R1", Reason: "no robot"}, {Station: "B3", Reason: "empty"}}
	assert.Equal(
		t,
		[]StartBlocker{{Station: "R1", Reason: "No robot"}, {Station: "B3", Reason: "Empty"}},
		startBlockers(err),
	)
}

// The blockers ride arenaStatus alongside CanStartMatch, and are empty exactly when the match can start.
func TestArenaStatusCarriesStartBlockers(t *testing.T) {
	arena := setupTestArena(t)

	message, err := json.Marshal(arena.generateArenaStatusMessage())
	assert.Nil(t, err)
	assert.Contains(t, string(message), `"CanStartMatch":false`)
	assert.Contains(t, string(message), `"StartBlockers":[{"Station":"R1","Reason":"Empty"},`)

	for _, station := range stationOrder {
		arena.AllianceStations[station].Bypass.Store(true)
	}
	message, err = json.Marshal(arena.generateArenaStatusMessage())
	assert.Nil(t, err)
	assert.Contains(t, string(message), `"CanStartMatch":true`)
	assert.Contains(t, string(message), `"StartBlockers":[]`)
}
