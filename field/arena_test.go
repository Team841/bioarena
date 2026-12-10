// Copyright 2014 Team 254. All Rights Reserved.
// Portions Copyright Team 841. All Rights Reserved.
// Author: pat@patfairbank.com (Patrick Fairbank)

package field

import (
	"github.com/stretchr/testify/assert"
	"github.com/team841/bioarena/game"
	"github.com/team841/bioarena/hardware"
	"github.com/team841/bioarena/model"
	"sync"
	"testing"
	"time"
)

func TestGameDataForAutoWinner(t *testing.T) {
	arena := setupTestArena(t)

	arena.AutoWinner = hardware.AllianceRed
	assert.Equal(t, "R", arena.gameDataForAutoWinner())
	arena.AutoWinner = hardware.AllianceBlue
	assert.Equal(t, "B", arena.gameDataForAutoWinner())

	// No assigned winner yields no game data rather than a misleading character.
	arena.AutoWinner = hardware.AllianceNone
	assert.Equal(t, "", arena.gameDataForAutoWinner())
}

func TestBypassEmptyStations(t *testing.T) {
	arena := setupTestArena(t)
	assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 254}))
	assert.Nil(t, arena.assignTeam(254, "R1"))

	count := arena.BypassEmptyStations()
	assert.Equal(t, 5, count)

	// The occupied station is untouched; the five empty ones are bypassed.
	assert.False(t, arena.AllianceStations["R1"].Bypass.Load(), "occupied station was bypassed")
	for _, station := range []string{"R2", "R3", "B1", "B2", "B3"} {
		assert.True(t, arena.AllianceStations[station].Bypass.Load(), "station %s not bypassed", station)
	}

	// Idempotent: nothing left to bypass on a second call.
	assert.Equal(t, 0, arena.BypassEmptyStations())
}

// An operator bypass of an occupied station must survive the call, and the count must
// only reflect stations newly bypassed.
func TestBypassEmptyStationsPreservesManualBypass(t *testing.T) {
	arena := setupTestArena(t)
	assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 254}))
	assert.Nil(t, arena.assignTeam(254, "R1"))
	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.AllianceStations["B3"].Bypass.Store(true)

	assert.Equal(t, 4, arena.BypassEmptyStations(), "already-bypassed B3 should not be counted")
	assert.True(t, arena.AllianceStations["R1"].Bypass.Load(), "manual bypass was cleared")
}

// With one robot registered and linked, bypassing the empties is enough to start.
func TestBypassEmptyStationsEnablesOneRobotStart(t *testing.T) {
	arena := setupTestArena(t)
	assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 254}))
	assert.Nil(t, arena.assignTeam(254, "R1"))
	arena.AllianceStations["R1"].setDsConn(&DriverStationConnection{TeamId: 254})
	arena.AllianceStations["R1"].DsConn().RobotLinked = true

	assert.NotNil(t, arena.checkCanStartMatch(), "empty stations should block before bypassing")
	arena.BypassEmptyStations()
	assert.Nil(t, arena.checkCanStartMatch(), "should be startable once empties are bypassed")
}

func TestParseAutoWinnerMode(t *testing.T) {
	for name, expected := range map[string]AutoWinnerMode{
		"random": AutoWinnerRandom,
		"red":    AutoWinnerForceRed,
		"blue":   AutoWinnerForceBlue,
	} {
		mode, err := ParseAutoWinnerMode(name)
		assert.Nil(t, err)
		assert.Equal(t, expected, mode)
		assert.Equal(t, name, mode.String())
	}

	_, err := ParseAutoWinnerMode("purple")
	assert.NotNil(t, err)
}

func TestAssignAutoWinnerHonoursMode(t *testing.T) {
	arena := setupTestArena(t)

	arena.AutoWinnerMode = AutoWinnerForceRed
	for i := 0; i < 20; i++ {
		arena.assignAutoWinner()
		assert.Equal(t, hardware.AllianceRed, arena.AutoWinner)
	}

	arena.AutoWinnerMode = AutoWinnerForceBlue
	for i := 0; i < 20; i++ {
		arena.assignAutoWinner()
		assert.Equal(t, hardware.AllianceBlue, arena.AutoWinner)
	}

	// Random must always resolve to a concrete alliance -- a real field breaks an AUTO
	// tie by selecting one, so AllianceNone is never a valid result.
	arena.AutoWinnerMode = AutoWinnerRandom
	seen := map[hardware.Alliance]bool{}
	for i := 0; i < 200; i++ {
		arena.assignAutoWinner()
		assert.NotEqual(t, hardware.AllianceNone, arena.AutoWinner)
		seen[arena.AutoWinner] = true
	}
	assert.True(t, seen[hardware.AllianceRed], "random never selected red in 200 draws")
	assert.True(t, seen[hardware.AllianceBlue], "random never selected blue in 200 draws")
}

func TestSetAutoWinnerModeRejectedDuringMatch(t *testing.T) {
	arena := setupTestArena(t)

	// Settable while the field is idle.
	for _, state := range []MatchState{PreMatch, PostMatch} {
		arena.MatchState = state
		assert.Nil(t, arena.SetAutoWinnerMode(AutoWinnerForceBlue))
		assert.Equal(t, AutoWinnerForceBlue, arena.AutoWinnerMode)
	}

	// Locked once a match is underway, so the winner cannot drift out of step with the
	// game data and HUB lighting already derived from it.
	for _, state := range []MatchState{StartMatch, WarmupPeriod, AutoPeriod, PausePeriod, TeleopPeriod} {
		arena.MatchState = state
		assert.NotNil(t, arena.SetAutoWinnerMode(AutoWinnerForceRed))
		assert.Equal(t, AutoWinnerForceBlue, arena.AutoWinnerMode, "mode changed in state %v", state)
	}
}

// Forcing the AUTO outcome must drive the game data the driver stations receive, since
// that is how robot code learns which shifts its HUB is live.
func TestForcedAutoWinnerDrivesGameData(t *testing.T) {
	for _, c := range []struct {
		mode     AutoWinnerMode
		expected string
	}{
		{AutoWinnerForceRed, "R"},
		{AutoWinnerForceBlue, "B"},
	} {
		arena := setupTestArena(t)
		arena.AutoWinnerMode = c.mode

		assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 254}))
		assert.Nil(t, arena.assignTeam(254, "R1"))
		arena.AllianceStations["R1"].setDsConn(&DriverStationConnection{TeamId: 254})
		arena.AllianceStations["R1"].DsConn().RobotLinked = true
		for _, station := range []string{"R2", "R3", "B1", "B2", "B3"} {
			arena.AllianceStations[station].Bypass.Store(true)
		}

		// The state machine advances one period per Update, so step through them.
		assert.Nil(t, arena.StartMatch())
		arena.Update()
		arena.MatchStartTime = time.Now().Add(-time.Duration(game.MatchTiming.WarmupDurationSec) * time.Second)
		arena.Update()
		arena.MatchStartTime = time.Now().Add(
			-time.Duration(game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec) * time.Second,
		)
		arena.Update()
		arena.MatchStartTime = time.Now().Add(
			-time.Duration(
				game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec+
					game.MatchTiming.PauseDurationSec,
			) * time.Second,
		)
		arena.Update()

		assert.Equal(t, TeleopPeriod, arena.MatchState)
		assert.Equal(t, c.expected, arena.GameData)
		assert.Equal(t, c.expected, arena.gameDataForAutoWinner())
	}
}

// The AUTO result is decided at the teleop transition and the game data carrying it is
// released at the same instant, matching a real field. Robot code that reads it early
// would otherwise behave differently here than at an event, and nothing -- lighting
// included -- may see a winner that a real field would not have settled yet.
func TestGameDataWithheldUntilTeleop(t *testing.T) {
	arena := setupTestArena(t)

	assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 254}))
	assert.Nil(t, arena.assignTeam(254, "R1"))
	arena.AllianceStations["R1"].setDsConn(&DriverStationConnection{TeamId: 254})
	arena.AllianceStations["R1"].DsConn().RobotLinked = true
	for _, station := range []string{"R2", "R3", "B1", "B2", "B3"} {
		arena.AllianceStations[station].Bypass.Store(true)
	}

	// A stale result from a previous match must not leak into this one.
	arena.AutoWinner = hardware.AllianceRed
	assert.Nil(t, arena.StartMatch())
	arena.Update()
	assert.Equal(t, "", arena.GameData)
	assert.Equal(t, hardware.AllianceNone, arena.AutoWinner)

	// Undecided throughout AUTO.
	arena.MatchStartTime = time.Now().Add(-time.Duration(game.MatchTiming.WarmupDurationSec) * time.Second)
	arena.Update()
	assert.Equal(t, AutoPeriod, arena.MatchState)
	assert.Equal(t, "", arena.GameData)
	assert.Equal(t, hardware.AllianceNone, arena.AutoWinner)

	// And through the pause: a real field is still counting AUTO FUEL here.
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec) * time.Second,
	)
	arena.Update()
	assert.Equal(t, PausePeriod, arena.MatchState)
	assert.Equal(t, "", arena.GameData)
	assert.Equal(t, hardware.AllianceNone, arena.AutoWinner)

	// Decided and released together at the teleop transition.
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(
			game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec+game.MatchTiming.PauseDurationSec,
		) * time.Second,
	)
	arena.Update()
	assert.Equal(t, TeleopPeriod, arena.MatchState)
	assert.NotEqual(t, hardware.AllianceNone, arena.AutoWinner)
	assert.Equal(t, arena.gameDataForAutoWinner(), arena.GameData)
	assert.Contains(t, []string{"R", "B"}, arena.GameData)

	// Withdrawn when the match ends, without waiting for anyone to reset. Left set, it
	// outlives the match: a driver station connecting during PostMatch is sent the previous
	// match's winner the moment it appears.
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(
			game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec+
				game.MatchTiming.PauseDurationSec+game.MatchTiming.TeleopDurationSec,
		) * time.Second,
	)
	arena.Update()
	assert.Equal(t, PostMatch, arena.MatchState)
	assert.Equal(t, "", arena.GameData)

	// And still empty after a reset.
	assert.Nil(t, arena.ResetMatch())
	assert.Equal(t, "", arena.GameData)
}

// An aborted match ends the same way a completed one does: the winner it was carrying is no
// longer current, so it must not be handed to whatever connects next.
func TestGameDataClearedOnAbort(t *testing.T) {
	arena := setupTestArena(t)

	assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 254}))
	assert.Nil(t, arena.assignTeam(254, "R1"))
	arena.AllianceStations["R1"].setDsConn(&DriverStationConnection{TeamId: 254})
	arena.AllianceStations["R1"].DsConn().RobotLinked = true
	for _, station := range []string{"R2", "R3", "B1", "B2", "B3"} {
		arena.AllianceStations[station].Bypass.Store(true)
	}

	assert.Nil(t, arena.StartMatch())
	// This first tick is what consumes the StartMatch state, and it sets MatchStartTime to
	// now -- so the clock can only be moved back afterwards, not before.
	arena.Update()
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(
			game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec+
				game.MatchTiming.PauseDurationSec,
		) * time.Second,
	)
	// One state per tick, so run the machine forward rather than expecting a single Update
	// to cross warmup, auto and the pause at once.
	for i := 0; i < 5 && arena.MatchState != TeleopPeriod; i++ {
		arena.Update()
	}
	assert.Equal(t, TeleopPeriod, arena.MatchState)
	assert.Contains(t, []string{"R", "B"}, arena.GameData)

	assert.Nil(t, arena.AbortMatch())
	assert.Equal(t, PostMatch, arena.MatchState)
	assert.Equal(t, "", arena.GameData)
}

// With no pause configured the state machine goes straight from AUTO to teleop, on a
// separate branch from the paused path. The result must be decided there too, or a field
// running without a pause would enter teleop with no game data and both HUBs lit.
func TestAutoWinnerDecidedOnDirectAutoToTeleopTransition(t *testing.T) {
	arena := setupTestArena(t)
	arena.AutoWinnerMode = AutoWinnerForceBlue

	savedPause := game.MatchTiming.PauseDurationSec
	game.MatchTiming.PauseDurationSec = 0
	defer func() { game.MatchTiming.PauseDurationSec = savedPause }()

	assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 254}))
	assert.Nil(t, arena.assignTeam(254, "R1"))
	arena.AllianceStations["R1"].setDsConn(&DriverStationConnection{TeamId: 254})
	arena.AllianceStations["R1"].DsConn().RobotLinked = true
	for _, station := range []string{"R2", "R3", "B1", "B2", "B3"} {
		arena.AllianceStations[station].Bypass.Store(true)
	}

	assert.Nil(t, arena.StartMatch())
	arena.Update()
	arena.MatchStartTime = time.Now().Add(-time.Duration(game.MatchTiming.WarmupDurationSec) * time.Second)
	arena.Update()
	assert.Equal(t, AutoPeriod, arena.MatchState)
	assert.Equal(t, hardware.AllianceNone, arena.AutoWinner)

	arena.MatchStartTime = time.Now().Add(
		-time.Duration(game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec) * time.Second,
	)
	arena.Update()
	assert.Equal(t, TeleopPeriod, arena.MatchState)
	assert.Equal(t, hardware.AllianceBlue, arena.AutoWinner)
	assert.Equal(t, "B", arena.GameData)
}

func TestAssignTeam(t *testing.T) {
	arena := setupTestArena(t)

	team := model.Team{Id: 254}
	err := arena.Database.CreateTeam(&team)
	assert.Nil(t, err)
	err = arena.Database.CreateTeam(&model.Team{Id: 1114})
	assert.Nil(t, err)

	err = arena.assignTeam(254, "B1")
	assert.Nil(t, err)
	assert.Equal(t, team, *arena.AllianceStations["B1"].Team)
	dummyDs := &DriverStationConnection{TeamId: 254}
	arena.AllianceStations["B1"].setDsConn(dummyDs)

	// Nothing should happen if the same team is assigned to the same station.
	err = arena.assignTeam(254, "B1")
	assert.Nil(t, err)
	assert.Equal(t, team, *arena.AllianceStations["B1"].Team)
	assert.NotNil(t, arena.AllianceStations["B1"])
	assert.Equal(t, dummyDs, arena.AllianceStations["B1"].DsConn()) // Pointer equality

	// Test reassignment to another team.
	err = arena.assignTeam(1114, "B1")
	assert.Nil(t, err)
	assert.NotEqual(t, team, *arena.AllianceStations["B1"].Team)
	assert.Nil(t, arena.AllianceStations["B1"].DsConn())

	// Check assigning zero as the team number.
	err = arena.assignTeam(0, "R2")
	assert.Nil(t, err)
	assert.Nil(t, arena.AllianceStations["R2"].Team)
	assert.Nil(t, arena.AllianceStations["R2"].DsConn())

	// Check assigning to a non-existent station.
	err = arena.assignTeam(254, "R4")
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "Invalid alliance station")
	}
}

func TestArenaCheckCanStartMatch(t *testing.T) {
	arena := setupTestArena(t)

	// Check robot state constraints.
	err := arena.checkCanStartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot start match until all robots are connected or bypassed")
	}
	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.AllianceStations["R2"].Bypass.Store(true)
	arena.AllianceStations["R3"].Bypass.Store(true)
	arena.AllianceStations["B1"].Bypass.Store(true)
	arena.AllianceStations["B2"].Bypass.Store(true)
	err = arena.checkCanStartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot start match until all robots are connected or bypassed")
	}
	arena.AllianceStations["B3"].Bypass.Store(true)
	assert.Nil(t, arena.checkCanStartMatch())

	// PLC constraints are skipped in the practice build because FakePlc is always disabled.
	arena.Plc.SetAddress("1.2.3.4")
	assert.Nil(t, arena.checkCanStartMatch())
	arena.Plc.SetAddress("")
	assert.Nil(t, arena.checkCanStartMatch())
}

func TestArenaMatchFlow(t *testing.T) {
	arena := setupTestArena(t)

	arena.Database.CreateTeam(&model.Team{Id: 254})
	assert.Nil(t, arena.assignTeam(254, "B3"))
	dummyDs := &DriverStationConnection{TeamId: 254}
	arena.AllianceStations["B3"].setDsConn(dummyDs)
	arena.Database.CreateTeam(&model.Team{Id: 1678})
	assert.Nil(t, arena.assignTeam(254, "R2"))
	dummyDs = &DriverStationConnection{TeamId: 1678}
	arena.AllianceStations["R2"].setDsConn(dummyDs)

	// Check pre-match state and packet timing.
	assert.Equal(t, PreMatch, arena.MatchState)
	arena.lastDsPacketTime = arena.lastDsPacketTime.Add(-300 * time.Millisecond)
	arena.Update()
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)
	lastPacketCount := arena.AllianceStations["B3"].DsConn().packetCount
	arena.lastDsPacketTime = arena.lastDsPacketTime.Add(-10 * time.Millisecond)
	arena.Update()
	assert.Equal(t, lastPacketCount, arena.AllianceStations["B3"].DsConn().packetCount)
	arena.lastDsPacketTime = arena.lastDsPacketTime.Add(-550 * time.Millisecond)
	arena.Update()
	assert.Equal(t, lastPacketCount+1, arena.AllianceStations["B3"].DsConn().packetCount)

	// Check match start, autonomous and transition to teleop.
	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.AllianceStations["R2"].DsConn().RobotLinked = true
	arena.AllianceStations["R3"].Bypass.Store(true)
	arena.AllianceStations["B1"].Bypass.Store(true)
	arena.AllianceStations["B2"].Bypass.Store(true)
	arena.AllianceStations["B3"].DsConn().RobotLinked = true
	assert.Nil(t, arena.StartMatch())
	arena.Update()
	assert.Equal(t, WarmupPeriod, arena.MatchState)
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.Update()
	assert.Equal(t, WarmupPeriod, arena.MatchState)
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.MatchStartTime = time.Now().Add(-time.Duration(game.MatchTiming.WarmupDurationSec) * time.Second)
	arena.Update()
	assert.Equal(t, AutoPeriod, arena.MatchState)
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.Update()
	assert.Equal(t, AutoPeriod, arena.MatchState)
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec) * time.Second,
	)
	arena.Update()
	assert.Equal(t, PausePeriod, arena.MatchState)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.Update()
	assert.Equal(t, PausePeriod, arena.MatchState)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(
			game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec+game.MatchTiming.PauseDurationSec,
		) * time.Second,
	)
	arena.Update()
	assert.Equal(t, TeleopPeriod, arena.MatchState)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.Update()
	assert.Equal(t, TeleopPeriod, arena.MatchState)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Enabled)

	// Check E-stop and bypass.
	arena.AllianceStations["B3"].EStop.Store(true)
	arena.lastDsPacketTime = arena.lastDsPacketTime.Add(-550 * time.Millisecond)
	arena.Update()
	assert.Equal(t, TeleopPeriod, arena.MatchState)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.AllianceStations["B3"].Bypass.Store(true)
	arena.lastDsPacketTime = arena.lastDsPacketTime.Add(-550 * time.Millisecond)
	arena.Update()
	assert.Equal(t, TeleopPeriod, arena.MatchState)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.AllianceStations["B3"].EStop.Store(false)
	arena.lastDsPacketTime = arena.lastDsPacketTime.Add(-550 * time.Millisecond)
	arena.Update()
	assert.Equal(t, TeleopPeriod, arena.MatchState)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.AllianceStations["B3"].Bypass.Store(false)
	arena.lastDsPacketTime = arena.lastDsPacketTime.Add(-550 * time.Millisecond)
	arena.Update()
	assert.Equal(t, TeleopPeriod, arena.MatchState)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Enabled)

	// Check match end.
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(
			game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec+game.MatchTiming.PauseDurationSec+
				game.MatchTiming.TeleopDurationSec,
		) * time.Second,
	)
	arena.Update()
	assert.Equal(t, PostMatch, arena.MatchState)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)
	arena.Update()
	assert.Equal(t, PostMatch, arena.MatchState)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)

	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.ResetMatch()
	arena.lastDsPacketTime = arena.lastDsPacketTime.Add(-550 * time.Millisecond)
	arena.Update()
	assert.Equal(t, PreMatch, arena.MatchState)
	assert.Equal(t, true, arena.AllianceStations["B3"].DsConn().Auto)
	assert.Equal(t, false, arena.AllianceStations["B3"].DsConn().Enabled)
	assert.Equal(t, false, arena.AllianceStations["R1"].Bypass.Load())
}

func TestArenaStateEnforcement(t *testing.T) {
	arena := setupTestArena(t)

	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.AllianceStations["R2"].Bypass.Store(true)
	arena.AllianceStations["R3"].Bypass.Store(true)
	arena.AllianceStations["B1"].Bypass.Store(true)
	arena.AllianceStations["B2"].Bypass.Store(true)
	arena.AllianceStations["B3"].Bypass.Store(true)

	err := arena.LoadMatch(new(model.Match))
	assert.Nil(t, err)
	err = arena.AbortMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot abort match when")
	}
	err = arena.StartMatch()
	assert.Nil(t, err)
	err = arena.LoadMatch(new(model.Match))
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot load match while")
	}
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot start match while")
	}
	err = arena.ResetMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot reset match while")
	}
	arena.MatchState = AutoPeriod
	err = arena.LoadMatch(new(model.Match))
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot load match while")
	}
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot start match while")
	}
	err = arena.ResetMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot reset match while")
	}
	arena.MatchState = PausePeriod
	err = arena.LoadMatch(new(model.Match))
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot load match while")
	}
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot start match while")
	}
	err = arena.ResetMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot reset match while")
	}
	arena.MatchState = TeleopPeriod
	err = arena.LoadMatch(new(model.Match))
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot load match while")
	}
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot start match while")
	}
	err = arena.ResetMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot reset match while")
	}
	arena.MatchState = PostMatch
	err = arena.LoadMatch(new(model.Match))
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot load match while")
	}
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot start match while")
	}
	err = arena.AbortMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "cannot abort match when")
	}

	err = arena.ResetMatch()
	assert.Nil(t, err)
	assert.Equal(t, PreMatch, arena.MatchState)
	err = arena.ResetMatch()
	assert.Nil(t, err)
	err = arena.LoadMatch(new(model.Match))
	assert.Nil(t, err)
}

func TestMatchStartRobotLinkEnforcement(t *testing.T) {
	arena := setupTestArena(t)

	arena.Database.CreateTeam(&model.Team{Id: 101})
	arena.Database.CreateTeam(&model.Team{Id: 102})
	arena.Database.CreateTeam(&model.Team{Id: 103})
	arena.Database.CreateTeam(&model.Team{Id: 104})
	arena.Database.CreateTeam(&model.Team{Id: 105})
	arena.Database.CreateTeam(&model.Team{Id: 106})
	match := model.Match{Red1: 101, Red2: 102, Red3: 103, Blue1: 104, Blue2: 105, Blue3: 106}
	arena.Database.CreateMatch(&match)

	err := arena.LoadMatch(&match)
	assert.Nil(t, err)
	arena.AllianceStations["R1"].setDsConn(&DriverStationConnection{TeamId: 101})
	arena.AllianceStations["R2"].setDsConn(&DriverStationConnection{TeamId: 102})
	arena.AllianceStations["R3"].setDsConn(&DriverStationConnection{TeamId: 103})
	arena.AllianceStations["B1"].setDsConn(&DriverStationConnection{TeamId: 104})
	arena.AllianceStations["B2"].setDsConn(&DriverStationConnection{TeamId: 105})
	arena.AllianceStations["B3"].setDsConn(&DriverStationConnection{TeamId: 106})
	for _, station := range arena.AllianceStations {
		station.DsConn().RobotLinked = true
	}
	err = arena.StartMatch()
	assert.Nil(t, err)
	arena.MatchState = PreMatch

	// Check with a single team E-stopped, A-stopped, not linked, and bypassed.
	arena.AllianceStations["R1"].EStop.Store(true)
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "while an emergency stop is active")
	}
	arena.AllianceStations["R1"].EStop.Store(false)
	arena.AllianceStations["R1"].aStopReset = false
	arena.AllianceStations["R1"].AStop.Store(true)
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "if an autonomous stop has not been reset since the previous match")
	}
	arena.AllianceStations["R1"].aStopReset = true
	arena.AllianceStations["R1"].DsConn().RobotLinked = false
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "until all robots are connected or bypassed")
	}
	arena.AllianceStations["R1"].Bypass.Store(true)
	err = arena.StartMatch()
	assert.Nil(t, err)
	arena.AllianceStations["R1"].Bypass.Store(false)
	arena.MatchState = PreMatch

	// Check with a team missing.
	err = arena.assignTeam(0, "R1")
	assert.Nil(t, err)
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "until all robots are connected or bypassed")
	}
	arena.AllianceStations["R1"].Bypass.Store(true)
	err = arena.StartMatch()
	assert.Nil(t, err)
	arena.MatchState = PreMatch

	// Check with no teams present.
	arena.LoadMatch(new(model.Match))
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "until all robots are connected or bypassed")
	}
	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.AllianceStations["R2"].Bypass.Store(true)
	arena.AllianceStations["R3"].Bypass.Store(true)
	arena.AllianceStations["B1"].Bypass.Store(true)
	arena.AllianceStations["B2"].Bypass.Store(true)
	arena.AllianceStations["B3"].Bypass.Store(true)
	arena.AllianceStations["B3"].EStop.Store(true)
	err = arena.StartMatch()
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "while an emergency stop is active")
	}
	arena.AllianceStations["B3"].EStop.Store(false)
	err = arena.StartMatch()
	assert.Nil(t, err)
}

func TestLoadNextMatch(t *testing.T) {
	arena := setupTestArena(t)

	arena.Database.CreateTeam(&model.Team{Id: 1114})
	practiceMatch1 := model.Match{Type: model.Practice, TypeOrder: 1}
	practiceMatch2 := model.Match{Type: model.Practice, TypeOrder: 2, Status: game.RedWonMatch}
	practiceMatch3 := model.Match{Type: model.Practice, TypeOrder: 3}
	arena.Database.CreateMatch(&practiceMatch1)
	arena.Database.CreateMatch(&practiceMatch2)
	arena.Database.CreateMatch(&practiceMatch3)
	qualificationMatch1 := model.Match{Type: model.Qualification, TypeOrder: 1, Status: game.BlueWonMatch}
	qualificationMatch2 := model.Match{Type: model.Qualification, TypeOrder: 2}
	arena.Database.CreateMatch(&qualificationMatch1)
	arena.Database.CreateMatch(&qualificationMatch2)

	// Test match should be followed by another, empty test match.
	assert.Equal(t, 0, arena.CurrentMatch.Id)
	err := arena.SubstituteTeams(1114, 0, 0, 0, 0, 0)
	assert.Nil(t, err)
	arena.CurrentMatch.Status = game.TieMatch
	err = arena.LoadNextMatch(false)
	assert.Nil(t, err)
	assert.Equal(t, 0, arena.CurrentMatch.Id)
	assert.Equal(t, 0, arena.CurrentMatch.Red1)
	assert.Equal(t, false, arena.CurrentMatch.IsComplete())

	// Other matches should be loaded by type until they're all complete.
	err = arena.LoadMatch(&practiceMatch2)
	assert.Nil(t, err)
	err = arena.LoadNextMatch(false)
	assert.Nil(t, err)
	assert.Equal(t, practiceMatch1.Id, arena.CurrentMatch.Id)
	practiceMatch1.Status = game.RedWonMatch
	arena.Database.UpdateMatch(&practiceMatch1)
	err = arena.LoadNextMatch(false)
	assert.Nil(t, err)
	assert.Equal(t, practiceMatch3.Id, arena.CurrentMatch.Id)
	practiceMatch3.Status = game.BlueWonMatch
	arena.Database.UpdateMatch(&practiceMatch3)
	err = arena.LoadNextMatch(false)
	assert.Nil(t, err)
	assert.Equal(t, 0, arena.CurrentMatch.Id)
	assert.Equal(t, model.Test, arena.CurrentMatch.Type)

	err = arena.LoadMatch(&qualificationMatch1)
	assert.Nil(t, err)
	err = arena.LoadNextMatch(false)
	assert.Nil(t, err)
	assert.Equal(t, qualificationMatch2.Id, arena.CurrentMatch.Id)
}

func TestSubstituteTeam(t *testing.T) {
	arena := setupTestArena(t)

	arena.Database.CreateTeam(&model.Team{Id: 101})
	arena.Database.CreateTeam(&model.Team{Id: 102})
	arena.Database.CreateTeam(&model.Team{Id: 103})
	arena.Database.CreateTeam(&model.Team{Id: 104})
	arena.Database.CreateTeam(&model.Team{Id: 105})
	arena.Database.CreateTeam(&model.Team{Id: 106})
	arena.Database.CreateTeam(&model.Team{Id: 107})

	// Substitute teams into test match.
	err := arena.SubstituteTeams(0, 0, 0, 101, 0, 0)
	assert.Nil(t, err)
	assert.Equal(t, 101, arena.CurrentMatch.Blue1)
	assert.Equal(t, 101, arena.AllianceStations["B1"].Team.Id)
	err = arena.assignTeam(104, "R4")
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "Invalid alliance station")
	}

	// Substitute teams into practice match.
	match := model.Match{Type: model.Practice, Red1: 101, Red2: 102, Red3: 103, Blue1: 104, Blue2: 105, Blue3: 106}
	arena.Database.CreateMatch(&match)
	arena.LoadMatch(&match)
	err = arena.SubstituteTeams(107, 102, 103, 104, 105, 106)
	assert.Nil(t, err)
	assert.Equal(t, 107, arena.CurrentMatch.Red1)
	assert.Equal(t, 107, arena.AllianceStations["R1"].Team.Id)

	// Check that substitution is disallowed in qualification matches.
	match = model.Match{Type: model.Qualification, Red1: 101, Red2: 102, Red3: 103, Blue1: 104, Blue2: 105, Blue3: 106}
	arena.Database.CreateMatch(&match)
	arena.LoadMatch(&match)
	err = arena.SubstituteTeams(107, 102, 103, 104, 105, 106)
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "Can't substitute teams for qualification matches.")
	}
	match = model.Match{Type: model.Playoff, Red1: 101, Red2: 102, Red3: 103, Blue1: 104, Blue2: 105, Blue3: 106}
	arena.Database.CreateMatch(&match)
	arena.LoadMatch(&match)
	assert.Nil(t, arena.SubstituteTeams(107, 102, 103, 104, 105, 106))

	// Check that loading a nonexistent team fails.
	err = arena.SubstituteTeams(101, 102, 103, 104, 105, 108)
	if assert.NotNil(t, err) {
		assert.Equal(t, err.Error(), "Team 108 is not present at the event.")
	}
}

func TestSaveTeamHasConnected(t *testing.T) {
	arena := setupTestArena(t)

	arena.Database.CreateTeam(&model.Team{Id: 101})
	arena.Database.CreateTeam(&model.Team{Id: 102})
	arena.Database.CreateTeam(&model.Team{Id: 103})
	arena.Database.CreateTeam(&model.Team{Id: 104})
	arena.Database.CreateTeam(&model.Team{Id: 105})
	arena.Database.CreateTeam(&model.Team{Id: 106, HasConnected: true})
	match := model.Match{Red1: 101, Red2: 102, Red3: 103, Blue1: 104, Blue2: 105, Blue3: 106}
	arena.Database.CreateMatch(&match)
	arena.LoadMatch(&match)
	arena.AllianceStations["R1"].setDsConn(&DriverStationConnection{TeamId: 101})
	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.AllianceStations["R2"].setDsConn(&DriverStationConnection{TeamId: 102, RobotLinked: true})
	arena.AllianceStations["R3"].setDsConn(&DriverStationConnection{TeamId: 103})
	arena.AllianceStations["R3"].Bypass.Store(true)
	arena.AllianceStations["B1"].setDsConn(&DriverStationConnection{TeamId: 104})
	arena.AllianceStations["B1"].Bypass.Store(true)
	arena.AllianceStations["B2"].setDsConn(&DriverStationConnection{TeamId: 105, RobotLinked: true})
	arena.AllianceStations["B3"].setDsConn(&DriverStationConnection{TeamId: 106, RobotLinked: true})
	assert.Nil(t, arena.StartMatch())

	// Check that the connection status was saved for the teams that just linked for the first time.
	teams, _ := arena.Database.GetAllTeams()
	if assert.Equal(t, 6, len(teams)) {
		assert.False(t, teams[0].HasConnected)
		assert.True(t, teams[1].HasConnected)
		assert.False(t, teams[2].HasConnected)
		assert.False(t, teams[3].HasConnected)
		assert.True(t, teams[4].HasConnected)
		assert.True(t, teams[5].HasConnected)
	}
}

func TestPlcEStopAStop(t *testing.T) {
	arena := setupTestArena(t)
	var plc FakePlc
	plc.isEnabled = true
	arena.Plc = &plc

	arena.Database.CreateTeam(&model.Team{Id: 254})
	err := arena.assignTeam(254, "R1")
	assert.Nil(t, err)
	dummyDs := &DriverStationConnection{TeamId: 254}
	arena.AllianceStations["R1"].setDsConn(dummyDs)
	arena.Database.CreateTeam(&model.Team{Id: 148})
	err = arena.assignTeam(148, "R2")
	assert.Nil(t, err)
	dummyDs = &DriverStationConnection{TeamId: 148}
	arena.AllianceStations["R2"].setDsConn(dummyDs)

	arena.AllianceStations["R1"].DsConn().RobotLinked = true
	arena.AllianceStations["R1"].aStopReset = true
	arena.AllianceStations["R2"].DsConn().RobotLinked = true
	arena.AllianceStations["R2"].aStopReset = true
	arena.AllianceStations["R3"].Bypass.Store(true)
	arena.AllianceStations["R3"].aStopReset = true
	arena.AllianceStations["B1"].Bypass.Store(true)
	arena.AllianceStations["B1"].aStopReset = true
	arena.AllianceStations["B2"].Bypass.Store(true)
	arena.AllianceStations["B2"].aStopReset = true
	arena.AllianceStations["B3"].Bypass.Store(true)
	arena.AllianceStations["B3"].aStopReset = true
	err = arena.StartMatch()
	assert.Nil(t, err)
	arena.Update()
	arena.MatchStartTime = time.Now().Add(-time.Duration(game.MatchTiming.WarmupDurationSec) * time.Second)
	arena.Update()
	assert.Equal(t, AutoPeriod, arena.MatchState)
	assert.Equal(t, true, arena.AllianceStations["R1"].DsConn().Enabled)

	// Press the R1 A-stop.
	plc.redAStops[0] = true
	plc.redEStops[0] = false
	plc.redAStops[1] = false
	plc.redEStops[1] = false
	arena.Update()
	assert.Equal(t, true, arena.AllianceStations["R1"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R1"].EStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R2"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R2"].EStop.Load())
	arena.lastDsPacketTime = time.Unix(0, 0) // Force a DS packet.
	arena.Update()
	assert.Equal(t, false, arena.AllianceStations["R1"].DsConn().Enabled)
	assert.Equal(t, false, arena.AllianceStations["R1"].DsConn().EStop)
	assert.Equal(t, true, arena.AllianceStations["R1"].DsConn().AStop)
	assert.Equal(t, true, arena.AllianceStations["R2"].DsConn().Enabled)

	// Unpress the R1 A-stop and press the R2 E-stop.
	plc.redAStops[0] = false
	plc.redEStops[0] = false
	plc.redAStops[1] = false
	plc.redEStops[1] = true
	arena.Update()
	assert.Equal(t, true, arena.AllianceStations["R1"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R1"].EStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R2"].AStop.Load())
	assert.Equal(t, true, arena.AllianceStations["R2"].EStop.Load())
	arena.lastDsPacketTime = time.Unix(0, 0) // Force a DS packet.
	arena.Update()
	assert.Equal(t, false, arena.AllianceStations["R1"].DsConn().Enabled)
	assert.Equal(t, false, arena.AllianceStations["R1"].DsConn().EStop)
	assert.Equal(t, true, arena.AllianceStations["R1"].DsConn().AStop)
	assert.Equal(t, false, arena.AllianceStations["R2"].DsConn().Enabled)
	assert.Equal(t, true, arena.AllianceStations["R2"].DsConn().EStop)
	assert.Equal(t, false, arena.AllianceStations["R2"].DsConn().AStop)

	// Unpress the R2 E-stop.
	plc.redAStops[0] = false
	plc.redEStops[0] = false
	plc.redAStops[1] = false
	plc.redEStops[1] = false
	arena.Update()
	assert.Equal(t, true, arena.AllianceStations["R1"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R1"].EStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R2"].AStop.Load())
	assert.Equal(t, true, arena.AllianceStations["R2"].EStop.Load())
	arena.lastDsPacketTime = time.Unix(0, 0) // Force a DS packet.
	arena.Update()
	assert.Equal(t, false, arena.AllianceStations["R1"].DsConn().Enabled)
	assert.Equal(t, false, arena.AllianceStations["R2"].DsConn().Enabled)

	// Transition into the teleop period without any stops.
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec) * time.Second,
	)
	arena.Update()
	assert.Equal(t, PausePeriod, arena.MatchState)
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(
			game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec+game.MatchTiming.PauseDurationSec,
		) * time.Second,
	)
	arena.Update()
	assert.Equal(t, false, arena.AllianceStations["R1"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R1"].EStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R2"].AStop.Load())
	assert.Equal(t, true, arena.AllianceStations["R2"].EStop.Load())
	arena.lastDsPacketTime = time.Unix(0, 0) // Force a DS packet.
	arena.Update()
	assert.Equal(t, TeleopPeriod, arena.MatchState)
	assert.Equal(t, true, arena.AllianceStations["R1"].DsConn().Enabled)
	assert.Equal(t, false, arena.AllianceStations["R2"].DsConn().Enabled)

	// Press the R1 E-stop and the R2 A-stop.
	plc.redAStops[0] = false
	plc.redEStops[0] = true
	plc.redAStops[1] = true
	plc.redEStops[1] = false
	arena.Update()
	assert.Equal(t, false, arena.AllianceStations["R1"].AStop.Load())
	assert.Equal(t, true, arena.AllianceStations["R1"].EStop.Load())
	assert.Equal(t, true, arena.AllianceStations["R2"].AStop.Load())
	assert.Equal(t, true, arena.AllianceStations["R2"].EStop.Load())
	arena.lastDsPacketTime = time.Unix(0, 0) // Force a DS packet.
	arena.Update()
	assert.Equal(t, false, arena.AllianceStations["R1"].DsConn().Enabled)
	assert.Equal(t, false, arena.AllianceStations["R2"].DsConn().Enabled)

	// Ensure the other stations A-stops are working as well.
	plc.redAStops[2] = true
	plc.redEStops[2] = false
	plc.blueAStops[0] = true
	plc.blueEStops[0] = false
	plc.blueAStops[1] = true
	plc.blueEStops[1] = false
	plc.blueAStops[2] = true
	plc.blueEStops[2] = false
	arena.Update()
	assert.Equal(t, true, arena.AllianceStations["R3"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R3"].EStop.Load())
	assert.Equal(t, true, arena.AllianceStations["B1"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["B1"].EStop.Load())
	assert.Equal(t, true, arena.AllianceStations["B2"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["B2"].EStop.Load())
	assert.Equal(t, true, arena.AllianceStations["B3"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["B3"].EStop.Load())

	// Ensure the other stations E-stops are working as well.
	plc.redAStops[2] = false
	plc.redEStops[2] = true
	plc.blueAStops[0] = false
	plc.blueEStops[0] = true
	plc.blueAStops[1] = false
	plc.blueEStops[1] = true
	plc.blueAStops[2] = false
	plc.blueEStops[2] = true
	arena.Update()
	assert.Equal(t, false, arena.AllianceStations["R3"].AStop.Load())
	assert.Equal(t, true, arena.AllianceStations["R3"].EStop.Load())
	assert.Equal(t, false, arena.AllianceStations["B1"].AStop.Load())
	assert.Equal(t, true, arena.AllianceStations["B1"].EStop.Load())
	assert.Equal(t, false, arena.AllianceStations["B2"].AStop.Load())
	assert.Equal(t, true, arena.AllianceStations["B2"].EStop.Load())
	assert.Equal(t, false, arena.AllianceStations["B3"].AStop.Load())
	assert.Equal(t, true, arena.AllianceStations["B3"].EStop.Load())

	// Ensure unpressed E-stops are cleared at the end of the match.
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(
			game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec+game.MatchTiming.PauseDurationSec+
				game.MatchTiming.TeleopDurationSec,
		) * time.Second,
	)
	arena.Update()
	plc.blueEStops[2] = false
	arena.Update()
	assert.Equal(t, true, arena.AllianceStations["R1"].EStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R2"].EStop.Load())
	assert.Equal(t, true, arena.AllianceStations["R3"].EStop.Load())
	assert.Equal(t, true, arena.AllianceStations["B1"].EStop.Load())
	assert.Equal(t, true, arena.AllianceStations["B2"].EStop.Load())
	assert.Equal(t, false, arena.AllianceStations["B3"].EStop.Load())
}

func TestPlcEStopAStopWithPlcDisabled(t *testing.T) {
	arena := setupTestArena(t)
	var plc FakePlc
	plc.isEnabled = false
	arena.Plc = &plc

	arena.Database.CreateTeam(&model.Team{Id: 254})
	err := arena.assignTeam(254, "R1")
	assert.Nil(t, err)
	arena.AllianceStations["R1"].setDsConn(&DriverStationConnection{TeamId: 254})
	arena.AllianceStations["R2"].setDsConn(&DriverStationConnection{TeamId: 1323})

	arena.AllianceStations["R1"].DsConn().RobotLinked = true
	arena.AllianceStations["R2"].DsConn().RobotLinked = true
	arena.AllianceStations["R3"].Bypass.Store(true)
	arena.AllianceStations["B1"].Bypass.Store(true)
	arena.AllianceStations["B2"].Bypass.Store(true)
	arena.AllianceStations["B3"].Bypass.Store(true)
	assert.Nil(t, arena.StartMatch())
	arena.Update()
	arena.MatchStartTime = time.Now().Add(-time.Duration(game.MatchTiming.WarmupDurationSec) * time.Second)
	arena.Update()
	assert.Equal(t, AutoPeriod, arena.MatchState)
	assert.Equal(t, true, arena.AllianceStations["R1"].DsConn().Enabled)

	plc.redEStops[0] = true
	plc.redAStops[1] = true
	arena.Update()
	assert.Equal(t, false, arena.AllianceStations["R1"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R1"].EStop.Load())
	assert.Equal(t, true, arena.AllianceStations["R1"].DsConn().Enabled)
	assert.Equal(t, false, arena.AllianceStations["R2"].AStop.Load())
	assert.Equal(t, false, arena.AllianceStations["R2"].EStop.Load())
	assert.Equal(t, true, arena.AllianceStations["R2"].DsConn().Enabled)
}

func TestPlcFieldEStop(t *testing.T) {
	arena := setupTestArena(t)
	var plc FakePlc
	plc.isEnabled = true
	arena.Plc = &plc

	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.AllianceStations["R2"].Bypass.Store(true)
	arena.AllianceStations["R3"].Bypass.Store(true)
	arena.AllianceStations["B1"].Bypass.Store(true)
	arena.AllianceStations["B2"].Bypass.Store(true)
	arena.AllianceStations["B3"].Bypass.Store(true)
	assert.Nil(t, arena.StartMatch())
	arena.Update()
	arena.MatchStartTime = time.Now().Add(-time.Duration(game.MatchTiming.WarmupDurationSec) * time.Second)
	arena.Update()
	assert.Equal(t, AutoPeriod, arena.MatchState)

	plc.fieldEStop = true
	arena.Update()
	assert.True(t, arena.matchAborted)
	assert.Equal(t, PostMatch, arena.MatchState)
}

func TestPlcFieldEStopWithPlcDisabled(t *testing.T) {
	arena := setupTestArena(t)
	var plc FakePlc
	plc.isEnabled = false
	arena.Plc = &plc

	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.AllianceStations["R2"].Bypass.Store(true)
	arena.AllianceStations["R3"].Bypass.Store(true)
	arena.AllianceStations["B1"].Bypass.Store(true)
	arena.AllianceStations["B2"].Bypass.Store(true)
	arena.AllianceStations["B3"].Bypass.Store(true)
	assert.Nil(t, arena.StartMatch())
	arena.Update()
	arena.MatchStartTime = time.Now().Add(-time.Duration(game.MatchTiming.WarmupDurationSec) * time.Second)
	arena.Update()
	assert.Equal(t, AutoPeriod, arena.MatchState)

	plc.fieldEStop = true
	arena.Update()
	assert.False(t, arena.matchAborted)
	assert.Equal(t, AutoPeriod, arena.MatchState)
}

func TestPlcMatchCycleEvergreen(t *testing.T) {
	arena := setupTestArena(t)
	var plc FakePlc
	plc.isEnabled = true
	arena.Plc = &plc

	arena.Update()
	assert.Equal(t, [4]bool{true, true, false, false}, plc.stackLights)

	arena.AllianceStations["R1"].Bypass.Store(true)
	arena.AllianceStations["R2"].Bypass.Store(true)
	arena.AllianceStations["B1"].Bypass.Store(true)
	arena.AllianceStations["B2"].Bypass.Store(true)
	arena.Update()
	assert.Equal(t, [4]bool{true, true, false, false}, plc.stackLights)

	arena.AllianceStations["R3"].Bypass.Store(true)
	arena.Update()
	assert.Equal(t, [4]bool{false, true, false, false}, plc.stackLights)
	assert.Equal(t, false, plc.stackLightBuzzer)

	// All teams are ready.
	arena.AllianceStations["B3"].Bypass.Store(true)
	plc.cycleState = true
	arena.Update()
	assert.Equal(t, [4]bool{false, false, false, true}, plc.stackLights)
	assert.Equal(t, true, plc.stackLightBuzzer)

	// Green light when blink cycle is off.
	plc.cycleState = false
	arena.Update()
	assert.Equal(t, [4]bool{false, false, false, false}, plc.stackLights)

	// Start the match.
	assert.Nil(t, arena.StartMatch())
	arena.Update()
	arena.MatchStartTime = time.Now().Add(-time.Duration(game.MatchTiming.WarmupDurationSec) * time.Second)
	arena.Update()
	assert.Equal(t, AutoPeriod, arena.MatchState)
	assert.Equal(t, [4]bool{false, false, false, true}, plc.stackLights)
	assert.Equal(t, false, plc.stackLightBuzzer)

	// End the match.
	arena.MatchStartTime = time.Now().Add(
		-time.Duration(
			game.MatchTiming.WarmupDurationSec+game.MatchTiming.AutoDurationSec+game.MatchTiming.PauseDurationSec+
				game.MatchTiming.TeleopDurationSec,
		) * time.Second,
	)
	arena.Update()
	arena.Update()
	arena.Update()
	assert.Equal(t, PostMatch, arena.MatchState)
	assert.Equal(t, [4]bool{false, false, false, false}, plc.stackLights)
	assert.Equal(t, false, plc.fieldResetLight)
}

// A driver station is identified by its team number, and both the station lookup and the
// UDP receive path find a station by scanning for a matching team. Go randomises map
// iteration, so one team in two stations makes those lookups nondeterministic: two driver
// stations contend for one connection and telemetry lands on whichever station the map
// happens to yield. Reject the assignment instead of misbehaving silently.
func TestSubstituteTeamsRejectsDuplicates(t *testing.T) {
	arena := setupTestArena(t)
	for _, id := range []int{841, 9841, 1323} {
		assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: id}))
	}

	err := arena.SubstituteTeams(841, 841, 0, 0, 0, 0)
	if assert.NotNil(t, err) {
		assert.Contains(t, err.Error(), "more than one station")
	}

	// Across alliances counts too -- the collision is the team number, not the side.
	err = arena.SubstituteTeams(841, 0, 0, 841, 0, 0)
	assert.NotNil(t, err)

	// Distinct numbers are fine, which is how a second robot of the same team runs.
	assert.Nil(t, arena.SubstituteTeams(841, 9841, 1323, 0, 0, 0))
	assert.Equal(t, 841, arena.AllianceStations["R1"].Team.Id)
	assert.Equal(t, 9841, arena.AllianceStations["R2"].Team.Id)
}

// Empty stations are team ID 0 and there are normally several, so they must not trip the
// duplicate check.
func TestSubstituteTeamsAllowsMultipleEmptyStations(t *testing.T) {
	arena := setupTestArena(t)
	assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 841}))

	assert.Nil(t, arena.SubstituteTeams(841, 0, 0, 0, 0, 0))
	assert.Nil(t, arena.SubstituteTeams(0, 0, 0, 0, 0, 0))
}

// The field returns to PreMatch on its own. Clearing used to require an operator action,
// which stranded the field whenever the operator lost the web UI at match end -- as they
// do every round when running field control from a driver station laptop, since the FRC
// Driver Station releases its IP configuration when a match ends.
func TestPostMatchAutoClearsAfterTimerExpiry(t *testing.T) {
	arena := setupTestArena(t)
	assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 841}))
	// Register through SubstituteTeams rather than assignTeam: ClearMatch preserves the
	// assignments from CurrentMatch, which only the registration path populates.
	assert.Nil(t, arena.SubstituteTeams(841, 0, 0, 0, 0, 0))
	for _, station := range []string{"R2", "R3", "B1", "B2", "B3"} {
		arena.AllianceStations[station].Bypass.Store(true)
	}
	arena.AllianceStations["R1"].setDsConn(&DriverStationConnection{TeamId: 841})
	arena.AllianceStations["R1"].DsConn().RobotLinked = true

	assert.Nil(t, arena.StartMatch())

	// The first Update processes StartMatch, which sets MatchStartTime to now -- so the
	// clock can only be rewound after it. The machine then advances one period per
	// Update, so run it forward until it settles in PostMatch.
	arena.Update()
	arena.MatchStartTime = time.Now().Add(-game.GetDurationToTeleopEnd())
	for i := 0; i < 10 && arena.MatchState != PostMatch; i++ {
		arena.Update()
	}
	assert.Equal(t, PostMatch, arena.MatchState)

	// Still dwelling immediately after the match, so results stay on screen.
	arena.Update()
	assert.Equal(t, PostMatch, arena.MatchState)

	// Cleared once the dwell elapses, without anyone touching the UI.
	arena.postMatchStartTime = time.Now().Add(-postMatchAutoClearDelaySec * time.Second)
	arena.Update()
	assert.Equal(t, PreMatch, arena.MatchState)

	// Team assignments survive, so the next practice round needs no re-registration.
	assert.Equal(t, 841, arena.AllianceStations["R1"].Team.Id)
}

// An aborted match reaches PostMatch by a different path and must clear the same way.
func TestPostMatchAutoClearsAfterAbort(t *testing.T) {
	arena := setupTestArena(t)
	for _, station := range []string{"R1", "R2", "R3", "B1", "B2", "B3"} {
		arena.AllianceStations[station].Bypass.Store(true)
	}

	assert.Nil(t, arena.StartMatch())
	arena.Update()
	assert.Nil(t, arena.AbortMatch())
	assert.Equal(t, PostMatch, arena.MatchState)

	arena.Update()
	assert.Equal(t, PostMatch, arena.MatchState, "should dwell before clearing")

	arena.postMatchStartTime = time.Now().Add(-postMatchAutoClearDelaySec * time.Second)
	arena.Update()
	assert.Equal(t, PreMatch, arena.MatchState)
}

// Clearing manually before the dwell elapses must not be undone or double-applied.
func TestPostMatchManualClearStillWorks(t *testing.T) {
	arena := setupTestArena(t)
	for _, station := range []string{"R1", "R2", "R3", "B1", "B2", "B3"} {
		arena.AllianceStations[station].Bypass.Store(true)
	}

	assert.Nil(t, arena.StartMatch())
	arena.Update()
	assert.Nil(t, arena.AbortMatch())
	assert.Nil(t, arena.ClearMatch())
	assert.Equal(t, PreMatch, arena.MatchState)

	// The stale timestamp must not drag the field out of PreMatch on the next tick.
	arena.postMatchStartTime = time.Now().Add(-postMatchAutoClearDelaySec * time.Second)
	arena.Update()
	assert.Equal(t, PreMatch, arena.MatchState)
}

// Bypass survives a clear, alongside the team assignments. A practice field runs the
// same lineup round after round, and with the field now clearing itself the operator
// would otherwise re-bypass the empty stations after every match.
func TestClearMatchPreservesBypass(t *testing.T) {
	arena := setupTestArena(t)
	assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 841}))
	assert.Nil(t, arena.SubstituteTeams(841, 0, 0, 0, 0, 0))

	assert.Equal(t, 5, arena.BypassEmptyStations())
	arena.AllianceStations["R1"].setDsConn(&DriverStationConnection{TeamId: 841})
	arena.AllianceStations["R1"].DsConn().RobotLinked = true

	assert.Nil(t, arena.StartMatch())
	arena.Update()
	assert.Nil(t, arena.AbortMatch())
	assert.Nil(t, arena.ClearMatch())

	// The occupied station stays live and the five empty ones stay bypassed, so the next
	// round is startable without touching anything.
	assert.False(t, arena.AllianceStations["R1"].Bypass.Load())
	for _, station := range []string{"R2", "R3", "B1", "B2", "B3"} {
		assert.True(t, arena.AllianceStations[station].Bypass.Load(), "station %s lost its bypass", station)
	}
	assert.Equal(t, 841, arena.AllianceStations["R1"].Team.Id)

	// Readiness itself is not asserted here: Update recalculates RobotLinked from packet
	// timing, so a stub connection goes stale and only a real driver station would keep
	// the station ready. Bypass state is what this test is about.
}

// An operator bypass of an occupied station is intent, not a side effect of empty
// stations, and must survive too.
func TestClearMatchPreservesManualBypassOfOccupiedStation(t *testing.T) {
	arena := setupTestArena(t)
	assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: 841}))
	assert.Nil(t, arena.SubstituteTeams(841, 0, 0, 0, 0, 0))
	arena.BypassEmptyStations()
	arena.AllianceStations["R1"].Bypass.Store(true)

	assert.Nil(t, arena.StartMatch())
	arena.Update()
	assert.Nil(t, arena.AbortMatch())
	assert.Nil(t, arena.ClearMatch())

	assert.True(t, arena.AllianceStations["R1"].Bypass.Load(), "operator bypass was cleared")
}

// Two operators driving the field at once, against a running match loop and the periodic
// station-port poll. Nothing serialised these before: sendDsPacket and
// recoverMissingDriverStations both read Team.Id after a nil check, while assignTeam
// clears Team from a web goroutine -- straddle that and the process panics, taking the
// field down mid-session.
//
// This exercises the interleaving rather than proving its absence, which needs the race
// detector and so cgo. It does catch deadlocks, the likelier mistake when introducing a
// lock, and it covers the paths reachable from the arena loop and from background
// goroutines.
func TestConcurrentOperatorsDoNotDeadlockOrPanic(t *testing.T) {
	arena := setupTestArena(t)
	for _, id := range []int{841, 9841} {
		assert.Nil(t, arena.Database.CreateTeam(&model.Team{Id: id}))
	}

	// The match loop and the periodic poll run until the operators finish. They are
	// waited on separately: folding them into the operators' WaitGroup makes the wait
	// circular, since they only stop once that wait has already returned.
	stop := make(chan struct{})
	var background sync.WaitGroup

	background.Add(1)
	go func() {
		defer background.Done()
		for {
			select {
			case <-stop:
				return
			default:
				arena.Update()
				// The real loop cadence. Spinning starves the operators and is
				// indistinguishable from a deadlock.
				time.Sleep(time.Millisecond)
			}
		}
	}()

	background.Add(1)
	go func() {
		defer background.Done()
		for {
			select {
			case <-stop:
				return
			default:
				arena.pollStationPortLinks()
				time.Sleep(time.Millisecond)
			}
		}
	}()

	var operators sync.WaitGroup
	for i := 0; i < 2; i++ {
		operators.Add(1)
		go func(operator int) {
			defer operators.Done()
			for n := 0; n < 50; n++ {
				// Errors are expected and ignored: the state guards reject commands that
				// do not apply, which is the right outcome when operators disagree.
				if operator == 0 {
					_ = arena.SubstituteTeams(841, 0, 0, 9841, 0, 0)
					arena.BypassEmptyStations()
					_ = arena.StartMatch()
				} else {
					_ = arena.SetAutoWinnerMode(AutoWinnerForceRed)
					_ = arena.AbortMatch()
					_ = arena.ClearMatch()
				}
			}
		}(i)
	}

	operatorsDone := make(chan struct{})
	go func() {
		operators.Wait()
		close(operatorsDone)
	}()

	select {
	case <-operatorsDone:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out -- the arena lock deadlocked under concurrent operators")
	}

	close(stop)
	backgroundDone := make(chan struct{})
	go func() {
		background.Wait()
		close(backgroundDone)
	}()
	select {
	case <-backgroundDone:
	case <-time.After(5 * time.Second):
		t.Fatal("a background loop did not stop -- it is stuck on the arena lock")
	}

	// The field is still in a state the guards recognise rather than something torn.
	assert.Contains(
		t,
		[]MatchState{PreMatch, StartMatch, WarmupPeriod, AutoPeriod, PausePeriod, TeleopPeriod, PostMatch},
		arena.MatchState,
	)
}

// Every station holding the match is named with what it is missing, so the operator can fix them all in one pass
// rather than finding them one at a time.
func TestArenaCheckCanStartMatchNamesEveryStationNotReady(t *testing.T) {
	arena := setupTestArena(t)
	for _, station := range stationOrder {
		arena.AllianceStations[station].Bypass.Store(true)
	}
	setStation := func(station string, team *model.Team, dsConn *DriverStationConnection) {
		as := arena.AllianceStations[station]
		as.Bypass.Store(false)
		as.Team = team
		as.setDsConn(dsConn)
	}
	setStation("R1", nil, nil)
	setStation("R2", &model.Team{Id: 254}, nil)
	setStation("R3", &model.Team{Id: 1678}, &DriverStationConnection{TeamId: 1678, DsLinked: true})
	setStation("B1", &model.Team{Id: 2073}, &DriverStationConnection{TeamId: 2073, RobotLinked: true, WrongStation: "B3"})
	setStation("B2", &model.Team{Id: 1503}, nil)
	arena.AllianceStations["B2"].TeamMismatch = true
	setStation("B3", &model.Team{Id: 971}, nil)
	arena.AllianceStations["B3"].MoveToStation = "B1"

	err := arena.checkCanStartMatch()
	if assert.NotNil(t, err) {
		assert.Equal(
			t,
			"cannot start match until all robots are connected or bypassed: R1 (empty), R2 (no driver station), "+
				"R3 (no robot), B1 (driver station is plugged into B3), B2 (driver station for a team not in this match), "+
				"B3 (driver station here belongs at B1)",
			err.Error(),
		)
	}
}

// A latched stop is reported ahead of missing robots, and names its station.
func TestArenaCheckCanStartMatchNamesTheStoppedStation(t *testing.T) {
	arena := setupTestArena(t)
	arena.AllianceStations["B2"].EStop.Store(true)

	err := arena.checkCanStartMatch()
	if assert.NotNil(t, err) {
		assert.Equal(t, "cannot start match while an emergency stop is active at B2", err.Error())
	}
}
