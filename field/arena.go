// Copyright 2014 Team 254. All Rights Reserved.
// Portions Copyright Team 841. All Rights Reserved.
// Author: pat@patfairbank.com (Patrick Fairbank)
//
// Functions for controlling the arena and match play.

package field

import (
	"fmt"
	"log"
	"math/rand"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/team841/bioarena/game"
	"github.com/team841/bioarena/hardware"
	"github.com/team841/bioarena/model"
	"github.com/team841/bioarena/network"
	"github.com/team841/bioarena/plc"
)

const (
	arenaLoopPeriodMs        = 10
	arenaLoopWarningMs       = 5
	dsPacketPeriodMs         = 500
	dsPacketWarningMs        = 550
	teamLogPeriodMs          = 500
	periodicTaskPeriodSec    = 30
	matchEndScoreDwellSec    = 3
	preLoadNextMatchDelaySec = 5

	// How long the field dwells in PostMatch before returning to PreMatch on its own.
	// Long enough for the end-of-match sounds and the Hub LED post-match sequence to
	// finish, short enough that a practice round turns around quickly.
	postMatchAutoClearDelaySec = 5
	scheduledBreakDelaySec     = 5
	earlyLateThresholdMin      = 2.5

	MaxMatchGapMin = 20
)

// Progression of match states.
type MatchState int

const (
	PreMatch MatchState = iota
	StartMatch
	WarmupPeriod
	AutoPeriod
	PausePeriod
	TeleopPeriod
	PostMatch
)

type Arena struct {
	Database         *model.Database
	EventSettings    *model.EventSettings
	accessPoint      network.AccessPoint
	teamNetwork      teamNetwork
	Plc              plc.Plc
	Leds             ledController
	hubLedsFailing   bool // true while Update is erroring, so the failure is logged once not 100x/s
	EStopPanels      []hardware.EStopPanel
	FieldEStop       hardware.FieldEStopPanel
	AutoWinner       hardware.Alliance
	AutoWinnerMode   AutoWinnerMode
	GameData         string
	AllianceStations map[string]*AllianceStation

	// DriverStationUdpSocket is the one socket that both receives driver station status packets
	// and sends their control packets, as upstream does. Nil until Run opens it.
	DriverStationUdpSocket *net.UDPConn

	// The Hubs, holding the FUEL counted into each this match, per shift. Upstream keeps
	// these on its realtime scores, which bioarena has no equivalent of. They are fed by
	// updateHubCounts and zeroed when a match is loaded or started.
	RedHub  game.Hub
	BlueHub game.Hub

	// hubCounter is the webcam FUEL counter's receiver, or nil when no counter address is
	// configured. It is also wrapped into arena.Plc, which is how the scoring reads it;
	// this field is what the match panel and the match-context publisher use.
	hubCounter    *hardware.HubCounterReceiver
	lastHubScore  hubScoreSnapshot               // what the panel last saw; see notifyHubScoreIfChanged
	stationAlerts atomic.Pointer[[]StationAlert] // last published; see notifyStationAlertsIfChanged
	ArenaNotifiers
	MatchState
	lastMatchState       MatchState
	lastShift            game.Shift // for the shift_change cue; see currentShift
	CurrentMatch         *model.Match
	MatchStartTime       time.Time
	postMatchStartTime   time.Time
	LastMatchTimeSec     float64
	lastDsPacketTime     time.Time
	lastTeamLogTime      time.Time
	lastPeriodicTaskTime time.Time
	EventStatus          EventStatus
	MuteMatchSounds      bool
	matchAborted         bool
	soundsPlayed         map[*game.MatchSound]struct{}

	// mu serialises the match loop against the web handlers. Update runs on the arena
	// goroutine every 10ms while StartMatch, ClearMatch, SubstituteTeams
	// and the rest are called from HTTP and WebSocket goroutines, so without it two
	// operators -- or one operator and the loop -- can interleave mid-mutation.
	// sendDsPacket reading Team.Id while assignTeam sets Team to nil panics the process
	// outright, taking the field down.
	//
	// Exported methods take it; anything reachable from Update has an unexported
	// counterpart, since Go mutexes are not reentrant. Nothing under it may block on
	// network I/O -- see setupNetwork.
	mu sync.Mutex

	ethernetConfigMutex      sync.Mutex    // guards ethernetConfigGeneration
	ethernetConfigGeneration uint64        // increments per request; stale requests are dropped
	ethernetApplyMutex       sync.Mutex    // serialises wired reconfigurations
	fieldEStopActive         atomic.Bool   // latched when GPIO field e-stop fires; cleared by ClearFieldEStop()
	fieldEStopFault          atomic.Uint32 // hardware.FaultKind of the field e-stop; FaultNone when healthy
	fieldEStopMonitored      atomic.Bool   // true when real GPIO hardware is behind FieldEStop, not the noop
	stationLinksKnown        atomic.Bool   // true once the switch has reported driver station port links
}

type AllianceStation struct {
	// dsConn is written by the driver station network goroutines, which do not hold Arena.mu,
	// and read by the arena loop and web handlers, so it is only accessed atomically through
	// DsConn and setDsConn.
	dsConn       atomic.Pointer[DriverStationConnection]
	TeamMatchLog *TeamMatchLog
	Ethernet     bool
	AStop        atomic.Bool
	EStop        atomic.Bool
	Bypass       atomic.Bool
	Team         *model.Team
	WifiStatus   network.TeamWifiStatus
	aStopReset   bool
	// PortLinked is whether this station's driver station port has link, as last reported
	// by the switch. Only meaningful when Arena.stationLinksKnown is set.
	PortLinked atomic.Bool
	// EStopFault is the hardware.FaultKind reported by this station's dual-channel
	// e-stop, or FaultNone. It tracks the live wiring condition rather than
	// latching: once the wiring is repaired the panel stops reporting it.
	EStopFault atomic.Uint32

	// TeamMismatch is set while a driver station for a team not in this match is plugged into
	// this station, and MoveToStation names the station where the team whose driver station is
	// plugged in here belongs. Both are upstream's, set by the driver station listener; see
	// handleInvalidTcpConnection and serveDriverStations.
	TeamMismatch         bool
	MoveToStation        string
	lastTeamMismatchTime time.Time
}

// DsConn returns the station's current driver station connection, or nil if there is none. Callers that
// use the connection more than once should keep the returned pointer rather than call this again, since
// it can change between calls.
func (allianceStation *AllianceStation) DsConn() *DriverStationConnection {
	return allianceStation.dsConn.Load()
}

// setDsConn replaces the station's driver station connection.
func (allianceStation *AllianceStation) setDsConn(dsConn *DriverStationConnection) {
	allianceStation.dsConn.Store(dsConn)
}

// startTeamMatchLog opens a fresh persisted log for the station's assigned team at match start.
func (allianceStation *AllianceStation) startTeamMatchLog(match *model.Match) error {
	if allianceStation.TeamMatchLog != nil {
		// A previous log can exist after an aborted start or replay; close it before replacing the handle.
		allianceStation.TeamMatchLog.Close()
		allianceStation.TeamMatchLog = nil
	}
	if allianceStation.Team == nil {
		return nil
	}

	teamMatchLog, err := NewTeamMatchLog(allianceStation.Team.Id, match, &allianceStation.WifiStatus)
	if err != nil {
		return err
	}
	allianceStation.TeamMatchLog = teamMatchLog
	return nil
}

// closeTeamMatchLog closes and clears the station's current persisted log handle.
func (allianceStation *AllianceStation) closeTeamMatchLog() {
	if allianceStation.TeamMatchLog != nil {
		allianceStation.TeamMatchLog.Close()
		allianceStation.TeamMatchLog = nil
	}
}

// closeTeamMatchLogs closes all station-owned match logs when match ownership is ending.
func (arena *Arena) closeTeamMatchLogs() {
	for _, allianceStation := range arena.AllianceStations {
		allianceStation.closeTeamMatchLog()
	}
}

// logTeamSnapshots records one row per station-owned team log at the configured cadence while a match is
// active. Logs are owned by stations, not driver station connections, so a station whose driver station has
// dropped still gets rows recording the outage.
func (arena *Arena) logTeamSnapshots() {
	matchTimeSec := arena.MatchTimeSec()
	if matchTimeSec <= 0 {
		return
	}

	msSinceLastTeamLog := int(time.Since(arena.lastTeamLogTime).Seconds() * 1000)
	if arena.lastTeamLogTime.After(time.Time{}) && msSinceLastTeamLog < teamLogPeriodMs {
		return
	}

	for stationId, allianceStation := range arena.AllianceStations {
		if allianceStation.TeamMatchLog != nil {
			allianceStation.TeamMatchLog.LogStationSnapshot(matchTimeSec, allianceStation, stationId)
		}
	}
	arena.lastTeamLogTime = time.Now()
}

// allStationNames is every alliance station, for field-wide stops.
var allStationNames = []string{"R1", "R2", "R3", "B1", "B2", "B3"}

// Creates the arena and sets it to its initial state.
func NewArena(dbPath string) (*Arena, error) {
	arena := new(Arena)
	arena.configureNotifiers()
	arena.Plc = new(plc.FakePlc)
	arena.EStopPanels = []hardware.EStopPanel{}
	arena.FieldEStop = &hardware.NoopFieldEStopPanel{}
	// Unmuted, matching the unchecked box on Match Play. A field that is silent until
	// someone finds a checkbox reads as a field whose sounds are broken.
	arena.MuteMatchSounds = false

	arena.AllianceStations = make(map[string]*AllianceStation)
	arena.AllianceStations["R1"] = new(AllianceStation)
	arena.AllianceStations["R2"] = new(AllianceStation)
	arena.AllianceStations["R3"] = new(AllianceStation)
	arena.AllianceStations["B1"] = new(AllianceStation)
	arena.AllianceStations["B2"] = new(AllianceStation)
	arena.AllianceStations["B3"] = new(AllianceStation)

	var err error
	arena.Database, err = model.OpenDatabase(dbPath)
	if err != nil {
		return nil, err
	}
	err = arena.LoadSettings()
	if err != nil {
		return nil, err
	}

	// Load empty match as current.
	arena.MatchState = PreMatch
	arena.LoadTestMatch()
	arena.LastMatchTimeSec = 0
	arena.lastMatchState = -1

	return arena, nil
}

// teamNetwork is what the arena needs from the field switch. An interface only so tests
// can substitute one; there is a single implementation, network.Switch, because there is a
// single supported field: a Catalyst 3560-CX wired as the README describes.
type teamNetwork interface {
	ConfigureTeamEthernet(teams [6]*model.Team) error
	GetStationPortLinks() ([6]bool, error)
	CycleStationPorts(stations [6]bool) error
	GetStatus() string
}

// Loads or reloads the event settings upon initial setup or change.
func (arena *Arena) LoadSettings() error {
	arena.mu.Lock()
	defer arena.mu.Unlock()

	settings, err := arena.Database.GetEventSettings()
	if err != nil {
		return err
	}
	arena.EventSettings = settings

	// Initialize the components that depend on settings.
	accessPointWifiStatuses := [6]*network.TeamWifiStatus{
		&arena.AllianceStations["R1"].WifiStatus,
		&arena.AllianceStations["R2"].WifiStatus,
		&arena.AllianceStations["R3"].WifiStatus,
		&arena.AllianceStations["B1"].WifiStatus,
		&arena.AllianceStations["B2"].WifiStatus,
		&arena.AllianceStations["B3"].WifiStatus,
	}
	arena.accessPoint.SetSettings(
		settings.ApAddress,
		settings.ApPassword,
		settings.ApChannel,
		settings.NetworkSecurityEnabled,
		accessPointWifiStatuses,
	)
	arena.teamNetwork = network.NewSwitch(
		network.SwitchConfig{
			Address:   settings.SwitchAddress,
			Password:  settings.SwitchPassword,
			DnsServer: settings.SwitchDnsServer,
		},
	)

	// Released before the replacement is opened. LoadSettings runs on every settings save,
	// and the kernel hands a GPIO line to one requester at a time -- so without this the
	// second save of a run cannot open the pins, falls through to the warning below, and
	// installs a NoopFieldEStopPanel that reports StopOK forever. The badge goes green and
	// nothing is watching the button.
	if arena.FieldEStop != nil {
		arena.FieldEStop.Close()
	}

	// Recorded so the UI can tell "healthy" from "nothing is watching". A noop panel reports
	// StopOK forever, which is indistinguishable from a working button at rest unless the
	// badge is told which it has.
	arena.fieldEStopMonitored.Store(false)
	if settings.FieldEStopPin != 0 {
		panel, err := hardware.NewGpioFieldEStopPanel("gpiochip0", settings.FieldEStopNcPin, settings.FieldEStopPin)
		if err != nil {
			log.Printf(
				"WARNING: Could not open field e-stop GPIO pins (NC %d, NO %d): %v",
				settings.FieldEStopNcPin,
				settings.FieldEStopPin,
				err,
			)
			arena.FieldEStop = &hardware.NoopFieldEStopPanel{}
		} else {
			if settings.FieldEStopNcPin == 0 {
				log.Println("WARNING: Field e-stop is wired single-channel — wiring faults will not be detected.")
			}
			arena.FieldEStop = panel
			arena.fieldEStopMonitored.Store(true)
		}
	} else {
		log.Println("WARNING: No field e-stop pin configured — field-wide e-stop not monitored.")
		arena.FieldEStop = &hardware.NoopFieldEStopPanel{}
	}

	arena.EStopPanels = nil
	if addr := settings.RedEStopPanelAddress; addr != "" {
		arena.EStopPanels = append(arena.EStopPanels,
			hardware.NewNetworkEStopPanel(addr, "red").WithFieldEStop(settings.RedEStopPanelFieldEStop))
	}
	if addr := settings.BlueEStopPanelAddress; addr != "" {
		arena.EStopPanels = append(arena.EStopPanels,
			hardware.NewNetworkEStopPanel(addr, "blue").WithFieldEStop(settings.BlueEStopPanelFieldEStop))
	}

	arena.applyHubLedSettings(settings)
	arena.applyHubCounterSettings(settings)

	// A stored mode that cannot be parsed falls back to Random rather than refusing to
	// load: a settings record with a bad value should not leave the field unable to start.
	if mode, err := ParseAutoWinnerMode(settings.AutoWinnerMode); err != nil {
		log.Printf("WARNING: %v; using Random", err)
		arena.AutoWinnerMode = AutoWinnerRandom
	} else {
		arena.AutoWinnerMode = mode
	}

	game.MatchTiming.WarmupDurationSec = settings.WarmupDurationSec
	game.MatchTiming.AutoDurationSec = settings.AutoDurationSec
	game.MatchTiming.PauseDurationSec = settings.PauseDurationSec
	game.MatchTiming.TeleopDurationSec = settings.TeleopDurationSec
	game.MatchTiming.WarningRemainingDurationSec = settings.WarningRemainingDurationSec
	game.UpdateMatchSounds()
	arena.MatchTimingNotifier.Notify()

	return nil
}

// Sets up the arena for the given match.
func (arena *Arena) LoadMatch(match *model.Match) error {
	if arena.MatchState != PreMatch {
		return fmt.Errorf("cannot load match while there is a match still in progress or with results pending")
	}

	arena.CurrentMatch = match

	err := arena.assignTeam(match.Red1, "R1")
	if err != nil {
		return err
	}
	err = arena.assignTeam(match.Red2, "R2")
	if err != nil {
		return err
	}
	err = arena.assignTeam(match.Red3, "R3")
	if err != nil {
		return err
	}
	err = arena.assignTeam(match.Blue1, "B1")
	if err != nil {
		return err
	}
	err = arena.assignTeam(match.Blue2, "B2")
	if err != nil {
		return err
	}
	err = arena.assignTeam(match.Blue3, "B3")
	if err != nil {
		return err
	}

	arena.setupNetwork(arena.currentTeams(), false)

	// Reset the arena state.
	arena.soundsPlayed = make(map[*game.MatchSound]struct{})
	arena.Plc.ResetMatch()
	arena.resetHubs()
	arena.AutoWinner = hardware.AllianceNone

	// Notify any listeners about the new match.
	arena.MatchLoadNotifier.Notify()

	return nil
}

// Sets a new test match containing no teams as the current match.
func (arena *Arena) LoadTestMatch() error {
	return arena.LoadMatch(&model.Match{Type: model.Test, ShortName: "T", LongName: "Test Match"})
}

// Loads the first unplayed match of the current match type.
func (arena *Arena) LoadNextMatch(startScheduledBreak bool) error {
	nextMatch, err := arena.getNextMatch(false)
	if err != nil {
		return err
	}
	if nextMatch == nil {
		return arena.LoadTestMatch()
	}
	err = arena.LoadMatch(nextMatch)
	if err != nil {
		return err
	}

	return nil
}

// Assigns the given team to the given station, also substituting it into the match record.
// SetTeamWpaKeys stores a WPA key against each of the given teams, by team number.
//
// Separate from SubstituteTeams, and called before it, so that the network configuration
// SubstituteTeams already triggers picks the new keys up on its way to the access point.
// Keeping them apart also leaves SubstituteTeams with upstream's signature.
//
// A blank key is skipped rather than written: the field on Match Play is empty until
// someone types in it, and an empty box should mean "leave this alone", not "erase the key
// this team has been using".
func (arena *Arena) SetTeamWpaKeys(keys map[int]string) error {
	arena.mu.Lock()
	defer arena.mu.Unlock()

	for teamId, wpaKey := range keys {
		if teamId <= 0 || wpaKey == "" {
			continue
		}
		team, err := arena.Database.GetTeamById(teamId)
		if err != nil {
			return err
		}
		if team == nil || team.WpaKey == wpaKey {
			continue
		}
		team.WpaKey = wpaKey
		if err := arena.Database.UpdateTeam(team); err != nil {
			return err
		}
	}
	return nil
}

func (arena *Arena) SubstituteTeams(red1, red2, red3, blue1, blue2, blue3 int) error {
	arena.mu.Lock()
	defer arena.mu.Unlock()

	if !arena.CurrentMatch.ShouldAllowSubstitution() {
		return fmt.Errorf("Can't substitute teams for qualification matches.")
	}

	if err := arena.validateTeams(red1, red2, red3, blue1, blue2, blue3); err != nil {
		return err
	}
	if err := arena.assignTeam(red1, "R1"); err != nil {
		return err
	}
	if err := arena.assignTeam(red2, "R2"); err != nil {
		return err
	}
	if err := arena.assignTeam(red3, "R3"); err != nil {
		return err
	}
	if err := arena.assignTeam(blue1, "B1"); err != nil {
		return err
	}
	if err := arena.assignTeam(blue2, "B2"); err != nil {
		return err
	}
	if err := arena.assignTeam(blue3, "B3"); err != nil {
		return err
	}

	arena.CurrentMatch.Red1 = red1
	arena.CurrentMatch.Red2 = red2
	arena.CurrentMatch.Red3 = red3
	arena.CurrentMatch.Blue1 = blue1
	arena.CurrentMatch.Blue2 = blue2
	arena.CurrentMatch.Blue3 = blue3
	arena.setupNetwork(arena.currentTeams(), false)
	arena.MatchLoadNotifier.Notify()

	if arena.CurrentMatch.Type != model.Test {
		arena.Database.UpdateMatch(arena.CurrentMatch)
	}
	return nil
}

// Starts the match if all conditions are met.
func (arena *Arena) StartMatch() error {
	arena.mu.Lock()
	defer arena.mu.Unlock()

	err := arena.checkCanStartMatch()
	if err == nil {
		// Save the match start time to the database for posterity.
		arena.CurrentMatch.StartedAt = time.Now()
		if arena.CurrentMatch.Type != model.Test {
			arena.Database.UpdateMatch(arena.CurrentMatch)
		}
		arena.updateCycleTime(arena.CurrentMatch.StartedAt)

		for _, allianceStation := range arena.AllianceStations {
			if allianceStation.Team != nil {
				err = allianceStation.startTeamMatchLog(arena.CurrentMatch)
				if err != nil {
					log.Println(err)
				}
			}
			dsConn := allianceStation.DsConn()
			if dsConn != nil {
				dsConn.MissedPacketCount = 0
			}

			// Save the teams that have successfully connected to the field.
			if allianceStation.Team != nil && !allianceStation.Team.HasConnected && dsConn != nil &&
				dsConn.RobotLinked {
				allianceStation.Team.HasConnected = true
				arena.Database.UpdateTeam(allianceStation.Team)
			}
		}

		arena.MatchState = StartMatch
	}
	return err
}

// Kills the current match if it is underway.
func (arena *Arena) AbortMatch() error {
	arena.mu.Lock()
	defer arena.mu.Unlock()
	return arena.abortMatchLocked()
}

// abortMatchLocked is AbortMatch with the arena lock already held.
func (arena *Arena) abortMatchLocked() error {
	if arena.MatchState == PreMatch || arena.MatchState == PostMatch {
		return fmt.Errorf("cannot abort match when it is not in progress")
	}

	if arena.MatchState != WarmupPeriod {
		arena.PlaySound("abort")
	}
	arena.MatchState = PostMatch
	arena.postMatchStartTime = time.Now()
	// Withdrawn with the match, for the same reason it is withheld until teleop: see the
	// PostMatch transition in Update.
	arena.GameData = ""
	arena.matchAborted = true
	return nil
}

// Clears out the match and resets the arena state unless there is a match underway.
func (arena *Arena) ResetMatch() error {
	if arena.MatchState != PostMatch && arena.MatchState != PreMatch {
		return fmt.Errorf("cannot reset match while it is in progress")
	}
	arena.MatchState = PreMatch
	arena.closeTeamMatchLogs()
	arena.matchAborted = false
	arena.GameData = ""
	arena.AllianceStations["R1"].Bypass.Store(false)
	arena.AllianceStations["R2"].Bypass.Store(false)
	arena.AllianceStations["R3"].Bypass.Store(false)
	arena.AllianceStations["B1"].Bypass.Store(false)
	arena.AllianceStations["B2"].Bypass.Store(false)
	arena.AllianceStations["B3"].Bypass.Store(false)
	// Back to unmuted, matching the unchecked box a reloaded Match Play page will show.
	arena.MuteMatchSounds = false
	return nil
}

// ClearMatch resets to a new test match while preserving the current team station
// assignments so teams do not need to re-register between practice rounds.
func (arena *Arena) ClearMatch() error {
	arena.mu.Lock()
	defer arena.mu.Unlock()
	return arena.clearMatchLocked()
}

// ResetField takes the whole field down: every team unregistered, every driver station
// disconnected, the access point emptied of SSIDs and the team subnets torn off the switch.
//
// This is the heavy option, and the one Clear Match deliberately is not. Clearing a match
// keeps the lineup so the same teams can run another round immediately, which is what a
// practice field wants nearly every time. This is for the end of a session, or for starting
// over when the field is in a state nobody can account for.
//
// Robots are stopped before anything is torn down: stations are cleared first, so the next
// tick sends disabled packets to driver stations that still exist, rather than leaving a
// robot enabled while its subnet disappears underneath it.
func (arena *Arena) ResetField() error {
	arena.mu.Lock()
	defer arena.mu.Unlock()

	if arena.MatchState != PreMatch && arena.MatchState != PostMatch {
		return fmt.Errorf("cannot reset the field while a match is in progress")
	}

	for _, station := range stationOrder {
		as := arena.AllianceStations[station]
		if dsConn := as.DsConn(); dsConn != nil {
			dsConn.close()
			// Only clear the connection that was closed; the driver station listener may have replaced it.
			as.dsConn.CompareAndSwap(dsConn, nil)
		}
		as.Team = nil
		as.Bypass.Store(false)
		as.EStop.Store(false)
		as.AStop.Store(false)
		as.EStopFault.Store(0)
		as.TeamMismatch = false
		as.MoveToStation = ""
	}

	if err := arena.ResetMatch(); err != nil {
		return err
	}

	// Deliberately not clearMatchLocked: that reads the lineup back out of CurrentMatch and
	// reloads it, which is exactly the preservation this is meant to undo. Loading an empty
	// match instead also does the teardown, because LoadMatch hands its teams to
	// setupNetwork -- so the access point is emptied of SSIDs and the team subnets come off
	// the switch, rather than leaving a station routable to a team that has gone home.
	if err := arena.LoadMatch(&model.Match{
		Type:      model.Test,
		ShortName: "T",
		LongName:  "Test Match",
	}); err != nil {
		return err
	}

	arena.ArenaStatusNotifier.Notify()
	log.Println("Field reset: all teams unregistered, SSIDs and team subnets torn down.")
	return nil
}

// clearMatchLocked is ClearMatch with the arena lock already held.
func (arena *Arena) clearMatchLocked() error {
	if arena.MatchState != PostMatch {
		return fmt.Errorf("cannot clear match while it is in progress")
	}
	red1 := arena.CurrentMatch.Red1
	red2 := arena.CurrentMatch.Red2
	red3 := arena.CurrentMatch.Red3
	blue1 := arena.CurrentMatch.Blue1
	blue2 := arena.CurrentMatch.Blue2
	blue3 := arena.CurrentMatch.Blue3

	// Carry bypass state across the clear, alongside the team assignments. A practice
	// field runs the same lineup round after round, and ResetMatch clearing every bypass
	// meant re-bypassing the empty stations after every match -- now that clearing
	// happens on its own, that would be every round without anyone asking for it.
	//
	// Restored after LoadMatch rather than skipped in ResetMatch, whose own callers still
	// want a full reset.
	bypassed := make(map[string]bool, len(arena.AllianceStations))
	for station, allianceStation := range arena.AllianceStations {
		bypassed[station] = allianceStation.Bypass.Load()
	}

	// Before the reset below, which zeroes the tallies this records. Here rather than at
	// the transition into PostMatch so the post-match scoring grace is already over: FUEL
	// shot as the buzzer went is credited for three seconds afterwards, and a log written
	// at the buzzer would be missing it. Both ways out of a match -- the timer and the
	// abort -- dwell in PostMatch and leave through here.
	arena.writeHubFuelLog()

	if err := arena.ResetMatch(); err != nil {
		return err
	}

	defer func() {
		for station, wasBypassed := range bypassed {
			arena.AllianceStations[station].Bypass.Store(wasBypassed)
		}
	}()

	arena.cycleStationPortsForRenewal()

	return arena.LoadMatch(&model.Match{
		Type:      model.Test,
		ShortName: "T",
		LongName:  "Test Match",
		Red1:      red1,
		Red2:      red2,
		Red3:      red3,
		Blue1:     blue1,
		Blue2:     blue2,
		Blue3:     blue3,
	})
}

// DisableAll sets Bypass on every alliance station so the next DS packet disables
// all robots. Safe to call from any goroutine (atomic write). Intended for use
// during graceful shutdown (SIGTERM).
func (arena *Arena) DisableAll() {
	for _, as := range arena.AllianceStations {
		as.Bypass.Store(true)
	}
}

// ClearFieldEStop is called by the "clearFieldEStop" WebSocket command.
// It resets the GPIO field e-stop latch and clears all station e-stops so that
// driver stations can re-enable their robots. If the button is still physically
// held — or its wiring is faulted — the underlying Clear() is a no-op and the
// latch stays active, so an operator cannot acknowledge away a fault that is
// still present.
// Safe to call from any goroutine (all writes are atomic).
func (arena *Arena) ClearFieldEStop() {
	arena.mu.Lock()
	defer arena.mu.Unlock()

	arena.FieldEStop.Clear()
	state, fault := arena.FieldEStop.State()
	arena.fieldEStopFault.Store(uint32(fault))
	if state == hardware.StopOK {
		arena.fieldEStopActive.Store(false)
		for _, as := range arena.AllianceStations {
			as.EStop.Store(false)
		}
	}
}

// Returns the fractional number of seconds since the start of the match.
func (arena *Arena) MatchTimeSec() float64 {
	switch arena.MatchState {
	case PreMatch, StartMatch, PostMatch:
		return 0
	default:
		return time.Since(arena.MatchStartTime).Seconds()
	}
}

// Performs a single iteration of checking inputs and timers and setting outputs accordingly to control the
// flow of a match.
func (arena *Arena) Update() {
	arena.mu.Lock()
	defer arena.mu.Unlock()

	// Decide what state the robots need to be in, depending on where we are in the match.
	// Fold in the FUEL counted since the last tick before the state machine runs, not
	// after: the AUTO result is decided inside it, at the teleop transition, from the
	// count in hand at that instant. Reading the counter afterwards would hand the
	// decision a tick-old figure for no reason.
	arena.updateHubCounts()

	auto := false
	enabled := false
	sendDsPacket := false
	matchTimeSec := arena.MatchTimeSec()
	switch arena.MatchState {
	case PreMatch:
		auto = true
		enabled = false
	case StartMatch:
		arena.MatchStartTime = time.Now()
		arena.LastMatchTimeSec = -1
		// The AUTO result and the game data carrying it are both withheld until the
		// teleop transition, matching a real field; see handleAutoWinner.
		arena.AutoWinner = hardware.AllianceNone
		arena.GameData = ""
		auto = true
		if game.MatchTiming.WarmupDurationSec > 0 {
			arena.MatchState = WarmupPeriod
			enabled = false
			sendDsPacket = false
		} else {
			arena.MatchState = AutoPeriod
			enabled = true
			sendDsPacket = true
		}
		// Also takes the FUEL counter's baseline, since the counter stands in behind
		// GetHubCounts and ResetMatch reaches it; see plc/override.go. Zeroing the Hubs
		// alongside it drops anything counted while the driver was shooting in PreMatch.
		arena.Plc.ResetMatch()
		arena.resetHubs()
	case WarmupPeriod:
		auto = true
		enabled = false
		if matchTimeSec >= float64(game.MatchTiming.WarmupDurationSec) {
			arena.MatchState = AutoPeriod
			auto = true
			enabled = true
			sendDsPacket = true
		}
	case AutoPeriod:
		auto = true
		enabled = true
		if matchTimeSec >= game.GetDurationToAutoEnd().Seconds() {
			auto = false
			sendDsPacket = true
			if game.MatchTiming.PauseDurationSec > 0 {
				arena.MatchState = PausePeriod
				enabled = false
			} else {
				arena.handleAutoWinner()
				arena.MatchState = TeleopPeriod
				enabled = true
			}
		}
	case PausePeriod:
		auto = false
		enabled = false
		if matchTimeSec >= game.GetDurationToTeleopStart().Seconds() {
			arena.handleAutoWinner()
			arena.MatchState = TeleopPeriod
			auto = false
			enabled = true
			sendDsPacket = true
		}
	case TeleopPeriod:
		auto = false
		enabled = true
		if matchTimeSec >= game.GetDurationToTeleopEnd().Seconds() {
			arena.MatchState = PostMatch
			arena.postMatchStartTime = time.Now()
			// Game data belongs to the match that is now over. Left set, it outlives the
			// match: a driver station connecting during PostMatch has SentGameData "" and
			// so is sent the previous match's AUTO winner the moment it appears, and a new
			// driver station reads it from every control packet until someone resets. The
			// value is only meant to exist between the close of AUTO and the end of teleop.
			arena.GameData = ""
			auto = false
			enabled = false
			sendDsPacket = true
			go func() {
				// Configure the network in advance for the next match after a delay.
				time.Sleep(time.Second * preLoadNextMatchDelaySec)
				arena.preLoadNextMatch()
			}()
		}
	case PostMatch:
		auto = false
		enabled = false

		// Return to PreMatch without an operator action. Clearing used to require one,
		// which stranded the field whenever the operator lost the web UI at match end.
		//
		// That is not hypothetical: the FRC Driver Station releases its IP configuration
		// when a match ends, so an operator running field control from a driver station
		// laptop is disconnected every single round. It is the driver station's own
		// behaviour and nothing here can prevent it, but the field no longer needs the
		// operator in order to reset.
		if time.Since(arena.postMatchStartTime) >= postMatchAutoClearDelaySec*time.Second {
			if err := arena.clearMatchLocked(); err != nil {
				log.Printf("Failed to clear match automatically: %v", err)
			}
		}
	}

	// Send a match tick notification if passing an integer second threshold or if the match state changed.
	if int(matchTimeSec) != int(arena.LastMatchTimeSec) || arena.MatchState != arena.lastMatchState {
		arena.MatchTimeNotifier.Notify()
	}

	// Send a packet if at a period transition point or if it's been long enough since the last one.
	msSinceLastDsPacket := int(time.Since(arena.lastDsPacketTime).Seconds() * 1000)
	if sendDsPacket || msSinceLastDsPacket >= dsPacketPeriodMs {
		if msSinceLastDsPacket >= dsPacketWarningMs && arena.lastDsPacketTime.After(time.Time{}) {
			log.Printf("Warning: Long time since last driver station packet: %dms", msSinceLastDsPacket)
		}
		arena.sendDsPacket(auto, enabled)
		arena.ArenaStatusNotifier.Notify()
	}

	arena.handleSounds(matchTimeSec)

	// Poll GPIO field e-stop (latching; fires once per press, cleared via web UI).
	// A wiring fault stops the field on the same path as a pressed button.
	fieldEStopState, fieldEStopFault := arena.FieldEStop.State()
	if prev := arena.fieldEStopFault.Swap(uint32(fieldEStopFault)); prev != uint32(fieldEStopFault) &&
		fieldEStopFault != hardware.FaultNone {
		log.Printf("WARNING: Field e-stop wiring fault: %s", fieldEStopFault)
	}
	if fieldEStopState != hardware.StopOK && !arena.fieldEStopActive.Load() {
		arena.fieldEStopActive.Store(true)
		for _, as := range arena.AllianceStations {
			as.EStop.Store(true)
		}
		arena.abortMatchForStop()
	}

	// Poll hardware e-stop panels (runs on arena goroutine — no locking needed).
	// Panels report the state of every configured input, so a released button
	// arrives as an explicit StopOK rather than as an absence.
	for _, panel := range arena.EStopPanels {
		for _, input := range panel.Poll() {
			stations := []string{input.Station}
			if input.Station == "all" {
				stations = allStationNames
			}
			for _, station := range stations {
				arena.handlePanelInput(station, input)
			}
			// A panel's field e-stop ends the match, like the controller's own field e-stop
			// above. A station's e-stop does not: it stops that robot only.
			if input.Station == "all" && !input.IsAStop && input.Stopped() {
				arena.abortMatchForStop()
			}
		}
	}

	// The shift cue is sounded on the tick the shift changes, rather than scheduled by
	// timestamp in game.MatchSounds as upstream does. Upstream's schedule is safe because its
	// shift boundaries and its sound times read the same constants; bioarena derives the
	// boundaries through teleopShift from a flat TeleopDurationSec, so a second schedule
	// could disagree with it.
	if shift := arena.currentShift(matchTimeSec); shift != arena.lastShift {
		if shiftChangeSounds(shift) {
			arena.PlaySound("shift_change")
		}
		arena.lastShift = shift
	}

	// Advance the Hub LED sequences. Must run before lastMatchState is updated below,
	// since the post-match sequence fires on the transition into PostMatch.
	arena.updateHubLeds(time.Now())

	// Handle field sensors/lights/actuators.
	arena.handlePlcInputOutput()

	// Log after PLC input so each sample includes the latest physical DS Ethernet state.
	arena.logTeamSnapshots()

	// After PLC input too, since it clears the alerts on stations whose cable is unplugged.
	arena.notifyStationAlertsIfChanged()

	arena.LastMatchTimeSec = matchTimeSec
	arena.lastMatchState = arena.MatchState
}

// Loops indefinitely to track and update the arena components.
func (arena *Arena) Run() {
	// Start other loops in goroutines.
	arena.initializeUdpListener()
	go arena.listenForDriverStations()
	go arena.listenForDsUdpPackets()
	go arena.accessPoint.Run()
	go arena.Plc.Run()

	// Configure the field for whatever is loaded, rather than waiting for someone to load
	// a match. A controller that has just started is otherwise inert: the switch has no
	// VLANs, so a driver station plugged into it gets no address and cannot register
	// itself, and the badges report UNKNOWN because nothing has been attempted.
	//
	// In a goroutine because the access point takes seconds to answer and the arena loop
	// below should not wait for it.
	go arena.setupNetwork(arena.currentTeams(), false)

	ticker := time.NewTicker(time.Millisecond * arenaLoopPeriodMs)
	defer ticker.Stop()
	for range ticker.C {
		loopStartTime := time.Now()
		arena.Update()
		if time.Since(loopStartTime).Milliseconds() > arenaLoopWarningMs {
			log.Printf("Warning: Arena loop iteration took a long time: %dms", time.Since(loopStartTime).Milliseconds())
		}
		if time.Since(arena.lastPeriodicTaskTime).Seconds() >= periodicTaskPeriodSec {
			arena.lastPeriodicTaskTime = time.Now()
			go arena.runPeriodicTasks()
		}
	}
}

// Checks that the given teams are present in the database and that none appears twice,
// allowing team ID 0 which indicates an empty spot.
//
// The duplicate check matters more than it looks. A driver station is identified by its
// team number: both getAssignedAllianceStation and the UDP receive path find a station by
// scanning for a matching team. Go randomises map iteration order, so with one team in
// two stations those lookups return an arbitrary one of them, varying call to call. Two
// driver stations would contend for a single station's connection and telemetry would
// land on whichever the map happened to yield.
//
// The addressing collides too -- both stations derive the same subnet, the same SVI
// address, the same DHCP pool and the same SSID -- but the identity collision is the one
// that produces silent, nondeterministic misbehaviour rather than a switch error.
func (arena *Arena) validateTeams(teamIds ...int) error {
	seen := make(map[int]struct{}, len(teamIds))
	for _, teamId := range teamIds {
		if teamId == 0 {
			continue
		}
		if _, duplicate := seen[teamId]; duplicate {
			return fmt.Errorf("Team %d is assigned to more than one station.", teamId)
		}
		seen[teamId] = struct{}{}

		team, err := arena.Database.GetTeamById(teamId)
		if err != nil {
			return err
		}
		if team == nil {
			return fmt.Errorf("Team %d is not present at the event.", teamId)
		}
	}
	return nil
}

// Loads a team into an alliance station, cleaning up the previous team there if there is one.
func (arena *Arena) assignTeam(teamId int, station string) error {
	// Reject invalid station values.
	if _, ok := arena.AllianceStations[station]; !ok {
		return fmt.Errorf("Invalid alliance station '%s'.", station)
	}

	// Force the A-stop to be reset by the new team if it is already pressed (if the PLC is enabled).
	arena.AllianceStations[station].aStopReset = !arena.Plc.IsEnabled()
	arena.AllianceStations[station].TeamMismatch = false
	arena.AllianceStations[station].MoveToStation = ""

	// Do nothing if the station is already assigned to the requested team.
	dsConn := arena.AllianceStations[station].DsConn()
	if dsConn != nil && dsConn.TeamId == teamId {
		return nil
	}
	if dsConn != nil {
		dsConn.clearWrongStationMoveTo(arena)
		dsConn.close()
		arena.AllianceStations[station].Team = nil
		// Only clear the connection that was closed; the driver station listener may have replaced it.
		arena.AllianceStations[station].dsConn.CompareAndSwap(dsConn, nil)
	}
	arena.AllianceStations[station].closeTeamMatchLog()

	// Leave the station empty if the team number is zero.
	if teamId == 0 {
		arena.AllianceStations[station].Team = nil
		return nil
	}

	// Load the team model. If it doesn't exist, enable anonymous operation.
	team, err := arena.Database.GetTeamById(teamId)
	if err != nil {
		return err
	}
	if team == nil {
		team = &model.Team{Id: teamId}
	}

	arena.AllianceStations[station].Team = team
	return nil
}

// BypassEmptyStations sets Bypass on every station with no team assigned, leaving
// occupied stations untouched. This is the one-click form of what an operator running a
// 1v0 practice match would otherwise do five times by hand.
//
// Deliberately an explicit action rather than something applied automatically on match
// load: an unbypassed empty station blocking the start is a confirmation step, and
// removing it silently would also suppress the block when a station is empty by
// mistake. Returns the number of stations newly bypassed.
func (arena *Arena) BypassEmptyStations() int {
	arena.mu.Lock()
	defer arena.mu.Unlock()

	var count int
	for _, allianceStation := range arena.AllianceStations {
		if allianceStation.Team == nil && !allianceStation.Bypass.Load() {
			allianceStation.Bypass.Store(true)
			count++
		}
	}
	return count
}

// Returns the next match of the same type that is currently loaded, or nil if there are no more matches.
func (arena *Arena) getNextMatch(excludeCurrent bool) (*model.Match, error) {
	if arena.CurrentMatch.Type == model.Test {
		return nil, nil
	}

	matches, err := arena.Database.GetMatchesByType(arena.CurrentMatch.Type, false)
	if err != nil {
		return nil, err
	}
	for _, match := range matches {
		if !match.IsComplete() && !(excludeCurrent && match.Id == arena.CurrentMatch.Id) {
			return &match, nil
		}
	}

	// There are no matches left of the same type.
	return nil, nil
}

// Configures the field network for the next match in advance of the current match being scored and committed.
func (arena *Arena) preLoadNextMatch() {
	// Runs on its own goroutine, delayed after the match ends, so it takes the lock like
	// any other caller. The network configuration it triggers is asynchronous.
	arena.mu.Lock()
	defer arena.mu.Unlock()

	if arena.MatchState != PostMatch {
		// The next match has already been loaded; no need to do anything.
		return
	}

	nextMatch, err := arena.getNextMatch(true)
	if err != nil {
		log.Printf("Failed to pre-load next match: %s", err.Error())
	}
	if nextMatch == nil {
		return
	}

	teamIds := [6]int{nextMatch.Red1, nextMatch.Red2, nextMatch.Red3, nextMatch.Blue1, nextMatch.Blue2, nextMatch.Blue3}

	var teams [6]*model.Team
	for i, teamId := range teamIds {
		if teamId == 0 {
			continue
		}
		if teams[i], err = arena.Database.GetTeamById(teamId); err != nil {
			log.Printf("Failed to get model for Team %d while pre-loading next match: %s", teamId, err.Error())
		}
	}
	arena.setupNetwork(teams, true)
}

// currentTeams is the team in each alliance station, in station order, which is what the
// network drivers take.
func (arena *Arena) currentTeams() [6]*model.Team {
	var teams [6]*model.Team
	for i, station := range stationOrder {
		teams[i] = arena.AllianceStations[station].Team
	}
	return teams
}

// Asynchronously reconfigures the networking hardware for the new set of teams.
func (arena *Arena) setupNetwork(teams [6]*model.Team, isPreload bool) {
	if arena.EventSettings.NetworkSecurityEnabled {
		// Off the caller's goroutine: configuring the AP is a synchronous HTTP request
		// with a three second timeout, and callers hold the arena lock. Blocking there
		// would stall the match loop and stop driver station packets for the duration.
		// configureTeamEthernet is already asynchronous.
		go func() {
			if err := arena.accessPoint.ConfigureTeamWifi(teams); err != nil {
				log.Printf("Failed to configure team WiFi: %s", err.Error())
			}
		}()
	}
	arena.configureTeamEthernet(teams)
}

// configureTeamEthernet applies the wired configuration in the background, since a switch
// takes seconds to reconfigure and the caller is usually servicing a web request.
//
// A later call supersedes an earlier one that has not reached the hardware yet. Without
// that, registering teams one at a time queues a configuration per registration, and
// whichever goroutine happens to acquire the hardware last decides what the field ends up
// with -- which need not be the most recent team list.
// cycleStationPortsForRenewal prompts the driver station laptops to ask for an address
// again, by bouncing the link on the ports they are plugged into.
//
// Driver station software releases its address at the end of a match, and Windows then sits
// unaddressed until something changes. Without this the operator waits out a DHCP retry, or
// walks round replugging cables, before the next round can start.
//
// Only stations with a team registered: an empty station has no subnet to get an address
// from, so bouncing it accomplishes nothing.
//
// Called with the arena lock held, so the work goes to a goroutine -- it is Telnet with a
// pause in the middle, and nothing may block the match loop on network I/O. The switch
// serialises against its own configuration internally, so this cannot interleave with the
// reconfiguration that the match load below will trigger.
func (arena *Arena) cycleStationPortsForRenewal() {
	if !arena.EventSettings.NetworkSecurityEnabled {
		return
	}

	var occupied [6]bool
	any := false
	for i, station := range stationOrder {
		if arena.AllianceStations[station].Team != nil {
			occupied[i] = true
			any = true
		}
	}
	if !any {
		return
	}

	network := arena.teamNetwork
	go func() {
		if err := network.CycleStationPorts(occupied); err != nil {
			log.Printf("Could not cycle driver station ports for address renewal: %v", err)
		}
	}()
}

func (arena *Arena) configureTeamEthernet(teams [6]*model.Team) {
	if !arena.EventSettings.NetworkSecurityEnabled {
		return
	}

	arena.ethernetConfigMutex.Lock()
	arena.ethernetConfigGeneration++
	generation := arena.ethernetConfigGeneration
	arena.ethernetConfigMutex.Unlock()

	go func() {
		// One application at a time, so that a superseded request drops out before
		// touching the hardware rather than after.
		arena.ethernetApplyMutex.Lock()
		defer arena.ethernetApplyMutex.Unlock()

		arena.ethernetConfigMutex.Lock()
		superseded := generation != arena.ethernetConfigGeneration
		arena.ethernetConfigMutex.Unlock()
		if superseded {
			return
		}

		if err := arena.teamNetwork.ConfigureTeamEthernet(teams); err != nil {
			log.Printf("Failed to configure team Ethernet: %s", err.Error())
		}
	}()
}

// Returns nil if the match can be started, and an error otherwise.
func (arena *Arena) checkCanStartMatch() error {
	if arena.MatchState != PreMatch {
		return fmt.Errorf("cannot start match while there is a match still in progress or with results pending")
	}

	if fault := hardware.FaultKind(arena.fieldEStopFault.Load()); fault != hardware.FaultNone {
		return fmt.Errorf("cannot start match while the field e-stop reports a wiring fault: %s", fault)
	}

	if arena.fieldEStopActive.Load() {
		return fmt.Errorf("cannot start match while field emergency stop is active")
	}

	err := arena.checkAllianceStationsReady("R1", "R2", "R3", "B1", "B2", "B3")
	if err != nil {
		return err
	}

	if err := arena.checkHubCounterReady(); err != nil {
		return err
	}

	if arena.Plc.IsEnabled() {
		if !arena.Plc.IsHealthy() {
			return fmt.Errorf("cannot start match while PLC is not healthy")
		}
		if arena.Plc.GetFieldEStop() {
			return fmt.Errorf("cannot start match while field emergency stop is active")
		}
		for name, status := range arena.Plc.GetArmorBlockStatuses() {
			if !status {
				return fmt.Errorf("cannot start match while PLC ArmorBlock %q is not connected", name)
			}
		}
	}

	return nil
}

func (arena *Arena) checkAllianceStationsReady(stations ...string) error {
	// Stops and wiring faults first, since clearing one is a decision someone has to make,
	// and no amount of plugging robots in will start the match while one is latched.
	for _, station := range stations {
		allianceStation := arena.AllianceStations[station]
		if fault := hardware.FaultKind(allianceStation.EStopFault.Load()); fault != hardware.FaultNone {
			return fmt.Errorf("cannot start match while station %s reports an e-stop wiring fault: %s", station, fault)
		}
		if allianceStation.EStop.Load() {
			return fmt.Errorf("cannot start match while an emergency stop is active at %s", station)
		}
		if !allianceStation.aStopReset {
			return fmt.Errorf(
				"cannot start match if an autonomous stop has not been reset since the previous match at %s", station,
			)
		}
	}

	// Then every station that is not ready, named with what is missing, rather than only
	// the first. The reason is shown on the Start button, and an operator walking the field
	// should be able to fix all of them in one pass.
	var notReady stationsNotReadyError
	for _, station := range stations {
		allianceStation := arena.AllianceStations[station]
		if allianceStation.Bypass.Load() {
			continue
		}
		if reason := stationNotReadyReason(allianceStation); reason != "" {
			notReady = append(notReady, StationNotReady{Station: station, Reason: reason})
		}
	}
	if len(notReady) > 0 {
		return notReady
	}

	return nil
}

// StationNotReady is one station holding the match, and what it is missing.
type StationNotReady struct {
	Station string
	Reason  string
}

// stationsNotReadyError is the readiness check's error when stations are missing robots or driver stations. Typed
// so Match Play can show one banner per station rather than parse the message.
type stationsNotReadyError []StationNotReady

func (stations stationsNotReadyError) Error() string {
	parts := make([]string, len(stations))
	for i, station := range stations {
		parts[i] = station.Station + " (" + station.Reason + ")"
	}
	return "cannot start match until all robots are connected or bypassed: " + strings.Join(parts, ", ")
}

// stationNotReadyReason says why a station that is not bypassed would hold the match, or "" if it would not.
// The driver station alerts come first: in each of them something is connected, so the link state alone would
// mislead.
func stationNotReadyReason(allianceStation *AllianceStation) string {
	dsConn := allianceStation.DsConn()
	switch {
	case allianceStation.TeamMismatch:
		return "driver station for a team not in this match"
	case allianceStation.MoveToStation != "":
		return "driver station here belongs at " + allianceStation.MoveToStation
	case dsConn != nil && dsConn.WrongStation != "":
		return "driver station is plugged into " + dsConn.WrongStation
	case dsConn == nil && allianceStation.Team == nil:
		return "empty"
	case dsConn == nil:
		return "no driver station"
	case !dsConn.RobotLinked:
		return "no robot"
	}
	return ""
}

func (arena *Arena) sendDsPacket(auto bool, enabled bool) {
	for _, allianceStation := range arena.AllianceStations {
		dsConn := allianceStation.DsConn()
		if dsConn != nil {
			dsConn.Auto = auto
			dsConn.Enabled = enabled && !allianceStation.EStop.Load() && !(auto && allianceStation.AStop.Load()) &&
				!allianceStation.Bypass.Load()
			dsConn.EStop = allianceStation.EStop.Load()
			// AUTO only, like the enable decision above. Upstream sends the bit whenever the
			// station's a-stop reads pressed, which a momentary button never is by teleop; a
			// latching one held in is, and the driver station keeps the robot disabled for as
			// long as it sees the bit -- through the whole of teleop.
			dsConn.AStop = auto && allianceStation.AStop.Load()
			err := dsConn.update(arena, arena.GameData)
			if err != nil {
				log.Printf("Unable to send driver station packet for team %d.", allianceStation.Team.Id)
			}
		}
	}
	arena.lastDsPacketTime = time.Now()
}

// Returns the alliance station identifier for the given team, or the empty string if the team is not present
// in the current match.
func (arena *Arena) getAssignedAllianceStation(teamId int) string {
	for station, allianceStation := range arena.AllianceStations {
		if allianceStation.Team != nil && allianceStation.Team.Id == teamId {
			return station
		}
	}

	return ""
}

// Updates the score given new input information from the field PLC, and actuates PLC outputs accordingly.
func (arena *Arena) handlePlcInputOutput() {
	if !arena.Plc.IsEnabled() {
		return
	}

	// Handle PLC functions that are always active.
	if arena.Plc.GetFieldEStop() && !arena.matchAborted {
		// Locked variant: handlePlcInputOutput runs from Update with the lock held.
		arena.abortMatchLocked()
	}
	redEStops, blueEStops := arena.Plc.GetTeamEStops()
	redAStops, blueAStops := arena.Plc.GetTeamAStops()
	arena.handleTeamStop("R1", redEStops[0], redAStops[0])
	arena.handleTeamStop("R2", redEStops[1], redAStops[1])
	arena.handleTeamStop("R3", redEStops[2], redAStops[2])
	arena.handleTeamStop("B1", blueEStops[0], blueAStops[0])
	arena.handleTeamStop("B2", blueEStops[1], blueAStops[1])
	arena.handleTeamStop("B3", blueEStops[2], blueAStops[2])
	redEthernets, blueEthernets := arena.Plc.GetEthernetConnected()
	arena.AllianceStations["R1"].Ethernet = redEthernets[0]
	arena.AllianceStations["R2"].Ethernet = redEthernets[1]
	arena.AllianceStations["R3"].Ethernet = redEthernets[2]
	arena.AllianceStations["B1"].Ethernet = blueEthernets[0]
	arena.AllianceStations["B2"].Ethernet = blueEthernets[1]
	arena.AllianceStations["B3"].Ethernet = blueEthernets[2]
	for _, allianceStation := range arena.AllianceStations {
		if !allianceStation.Ethernet {
			allianceStation.TeamMismatch = false
			allianceStation.MoveToStation = ""
		}
	}

	redAllianceReady := arena.checkAllianceStationsReady("R1", "R2", "R3") == nil
	blueAllianceReady := arena.checkAllianceStationsReady("B1", "B2", "B3") == nil

	// Handle the evergreen PLC functions: stack lights, stack buzzer, and field reset light.
	switch arena.MatchState {
	case PreMatch:
		if arena.lastMatchState != PreMatch {
			arena.Plc.SetFieldResetLight(true)
		}
		// Set the stack light state -- solid alliance color(s) if robots are not connected, solid orange if scores are
		// not input, or blinking green if ready.
		greenStackLight := redAllianceReady && blueAllianceReady && arena.Plc.GetCycleState(2, 0, 2)
		arena.Plc.SetStackLights(!redAllianceReady, !blueAllianceReady, false, greenStackLight)
		arena.Plc.SetStackBuzzer(redAllianceReady && blueAllianceReady)

		// Turn off lights if all teams become ready.
		if redAllianceReady && blueAllianceReady {
			arena.Plc.SetFieldResetLight(false)
			if arena.CurrentMatch.FieldReadyAt.IsZero() {
				arena.CurrentMatch.FieldReadyAt = time.Now()
			}
		}
	case PostMatch:
		arena.Plc.SetStackLights(false, false, false, false)
	case AutoPeriod, PausePeriod, TeleopPeriod:
		arena.Plc.SetStackBuzzer(false)
		arena.Plc.SetStackLights(!redAllianceReady, !blueAllianceReady, false, true)
	}

}

// handleTeamStop applies both stop kinds at once. The PLC path reports them
// together, so it calls this; the hardware panels report each input separately
// and call the halves directly.
func (arena *Arena) handleTeamStop(station string, eStopState, aStopState bool) {
	arena.handleTeamEStop(station, eStopState)
	arena.handleTeamAStop(station, aStopState)
}

func (arena *Arena) handleTeamEStop(station string, active bool) {
	allianceStation := arena.AllianceStations[station]
	if active {
		allianceStation.EStop.Store(true)
	} else if arena.MatchTimeSec() == 0 {
		// Keep the E-stop latched until the match is over.
		allianceStation.EStop.Store(false)
	}
}

func (arena *Arena) handleTeamAStop(station string, active bool) {
	allianceStation := arena.AllianceStations[station]
	if active {
		allianceStation.AStop.Store(true)
	} else if arena.MatchState != AutoPeriod {
		// Keep the A-stop latched until the autonomous period is over.
		allianceStation.AStop.Store(false)
		allianceStation.aStopReset = true
	}
}

// handlePanelInput folds one hardware panel input into station state.
//
// Only the half of the station's state that this input actually reports is
// touched: an a-stop reading says nothing about the e-stop, and vice versa.
func (arena *Arena) handlePanelInput(station string, input hardware.InputState) {
	if input.IsAStop {
		// A-stops are single-channel and cannot report a fault.
		arena.handleTeamAStop(station, input.State == hardware.StopActive)
		return
	}

	allianceStation := arena.AllianceStations[station]
	prev := allianceStation.EStopFault.Swap(uint32(input.Fault))
	if prev != uint32(input.Fault) && input.Fault != hardware.FaultNone {
		log.Printf("WARNING: Station %s e-stop wiring fault: %s", station, input.Fault)
	}

	// The station alone, as upstream does: that robot is disabled and stays so until the
	// match ends, and the match carries on for everyone else. Aborting here ended the whole
	// match on one team's button. A panel's field e-stop is what ends it -- see Update.
	arena.handleTeamEStop(station, input.Stopped())
}

// abortMatchForStop aborts an in-progress match for a field-wide stop. It is a no-op
// outside a match, which is what makes it safe to call on every poll a stop is held.
func (arena *Arena) abortMatchForStop() {
	switch arena.MatchState {
	case StartMatch, WarmupPeriod, AutoPeriod, PausePeriod, TeleopPeriod:
		// Locked variant: every caller reaches here from Update.
		_ = arena.abortMatchLocked()
	}
}

func (arena *Arena) handleSounds(matchTimeSec float64) {
	if arena.MatchState == PreMatch {
		// Only apply this logic during a match.
		return
	}

	for _, sound := range game.MatchSounds {
		if sound.MatchTimeSec < 0 {
			// Skip sounds with negative timestamps; they are meant to only be triggered explicitly.
			continue
		}
		if _, ok := arena.soundsPlayed[sound]; !ok {
			if matchTimeSec >= sound.MatchTimeSec && matchTimeSec-sound.MatchTimeSec < 1 {
				arena.PlaySound(sound.Name)
				arena.soundsPlayed[sound] = struct{}{}
			}
		}
	}
}

func (arena *Arena) PlaySound(name string) {
	if !arena.MuteMatchSounds {
		arena.PlaySoundNotifier.NotifyWithMessage(name)
	}
}

// Performs any actions that need to run at the interval specified by periodicTaskPeriodSec.
func (arena *Arena) runPeriodicTasks() {
	arena.updateEarlyLateMessage()
	arena.pollStationPortLinks()
}

// pollStationPortLinks asks the switch which driver station ports have link, so the UI can
// point out a laptop in the wrong station.
//
// Setup only. During a match this would put a Telnet session on the switch every thirty
// seconds for information nobody is looking at, and the wiring is settled by then anyway.
func (arena *Arena) pollStationPortLinks() {
	// Never during a match: this reads the switch, and the recovery below cycles ports.
	// Snapshot the state rather than holding the lock across the switch read, which is a
	// Telnet round trip and would stall the match loop for its duration.
	arena.mu.Lock()
	matchState := arena.MatchState
	arena.mu.Unlock()
	if matchState != PreMatch {
		return
	}

	links, err := arena.teamNetwork.GetStationPortLinks()
	if err != nil {
		// Logged only on the transition. An unconfigured switch would otherwise report
		// the same thing every thirty seconds for as long as the field runs.
		if arena.stationLinksKnown.Swap(false) {
			log.Printf("Cannot read driver station port links: %v", err)
		}
		return
	}

	// The switch read is done; take the lock for the station state below.
	arena.mu.Lock()
	defer arena.mu.Unlock()

	for i, station := range stationOrder {
		arena.AllianceStations[station].PortLinked.Store(links[i])
	}
	arena.stationLinksKnown.Store(true)
	arena.ArenaStatusNotifier.Notify()
}

// AutoWinnerMode selects how the AUTO result is decided for a practice match. On a real
// field the winner is whichever alliance scored more FUEL during AUTO, which Counted
// reproduces from a webcam counter. The other three exist because a practice field often
// has no counter, or because a coach wants to drill a particular outcome.
//
// The forced modes name an alliance rather than "win" or "lose" because arena state has
// no concept of which alliance is practising.
type AutoWinnerMode int

const (
	AutoWinnerRandom AutoWinnerMode = iota
	AutoWinnerForceRed
	AutoWinnerForceBlue
	// AutoWinnerCounted decides it the way a real field does: from the FUEL each HUB
	// counted during AUTO. Requires a counter; see docs/spec-hub-fuel-counter-feed.md.
	AutoWinnerCounted
)

func (mode AutoWinnerMode) String() string {
	switch mode {
	case AutoWinnerForceRed:
		return "red"
	case AutoWinnerForceBlue:
		return "blue"
	case AutoWinnerCounted:
		return "counted"
	default:
		return "random"
	}
}

// ParseAutoWinnerMode converts the wire representation used by the web UI.
func ParseAutoWinnerMode(name string) (AutoWinnerMode, error) {
	switch name {
	case "random":
		return AutoWinnerRandom, nil
	case "red":
		return AutoWinnerForceRed, nil
	case "blue":
		return AutoWinnerForceBlue, nil
	case "counted":
		return AutoWinnerCounted, nil
	default:
		return AutoWinnerRandom, fmt.Errorf("invalid AUTO winner mode %q", name)
	}
}

// SetMuteMatchSounds records whether match cues should play.
//
// Under the lock like every other mutator: the web handlers set this while Update is
// reading it on the arena goroutine, through PlaySound. The read side needs no lock of its
// own -- every PlaySound caller already holds one, and taking it again would deadlock,
// since Go mutexes are not reentrant.
func (arena *Arena) SetMuteMatchSounds(mute bool) {
	arena.mu.Lock()
	defer arena.mu.Unlock()
	arena.MuteMatchSounds = mute
}

// SetAutoWinnerMode selects how the AUTO result will be decided for the next match.
// It cannot be changed once a match is underway. The result is not settled until the
// teleop transition, so a change during AUTO would technically be honoured -- but the
// outcome would then depend on when the operator clicked rather than on what the match
// was set up with, and the driver has no way to see the difference.
func (arena *Arena) SetAutoWinnerMode(mode AutoWinnerMode) error {
	arena.mu.Lock()
	defer arena.mu.Unlock()

	switch arena.MatchState {
	case PreMatch, PostMatch:
		arena.AutoWinnerMode = mode
	default:
		return fmt.Errorf("cannot change AUTO winner mode while a match is in progress")
	}

	// Written through so the choice survives a restart. The select on the match panel is
	// the control an operator actually reaches for, so it has to be the one that persists;
	// the settings record is where it lives rather than a second place to set it.
	//
	// A failed write is logged, not returned: the mode is already in effect for this
	// session, and refusing the operator's change because the database would not take it
	// would be worse than losing it at the next restart.
	arena.EventSettings.AutoWinnerMode = mode.String()
	if err := arena.Database.UpdateEventSettings(arena.EventSettings); err != nil {
		log.Printf("WARNING: Could not persist the AUTO winner mode: %v", err)
	}
	return nil
}

// gameDataForAutoWinner returns the FMS Game Data string for the current AUTO result:
// a single character naming the alliance whose HUB goes inactive first in Shift1.
// Returns the empty string if no winner has been assigned, which is what driver
// stations should see before the teleop transition.
func (arena *Arena) gameDataForAutoWinner() string {
	switch arena.AutoWinner {
	case hardware.AllianceRed:
		return "R"
	case hardware.AllianceBlue:
		return "B"
	default:
		return ""
	}
}

// handleAutoWinner settles the AUTO result and releases the game data carrying it. It
// runs at the transition into teleop, where upstream's handleAutoWinner runs, and
// nowhere earlier: on a real field the result is decided from what was scored by the
// end of the pause, so nothing may observe a winner before then. Both HUBs are active
// throughout AUTO and the pause, so nothing needs to.
//
// Deciding here rather than at the start of AUTO is what lets a scored result -- one
// counted from FUEL actually in the HUB -- share this code path with the forced and
// random modes; see docs/spec-hub-fuel-counter-feed.md.
func (arena *Arena) handleAutoWinner() {
	arena.assignAutoWinner()
	// Immediately, rather than waiting for the next tick: the lighting and the shift
	// alternation read it, and this is the instant teleop begins.
	arena.syncHubWonAuto()
	arena.GameData = arena.gameDataForAutoWinner()
}

// assignAutoWinner picks which alliance's HUB goes inactive first in Shift1, honouring
// the operator's selected mode. Random always resolves to a concrete alliance: a real
// field breaks an AUTO tie by selecting one, so AllianceNone is never a valid result.
func (arena *Arena) assignAutoWinner() {
	switch arena.AutoWinnerMode {
	case AutoWinnerForceRed:
		arena.AutoWinner = hardware.AllianceRed
	case AutoWinnerForceBlue:
		arena.AutoWinner = hardware.AllianceBlue
	case AutoWinnerCounted:
		arena.AutoWinner = arena.countedAutoWinner()
	default:
		arena.AutoWinner = coinFlipAlliance()
	}
}

// countedAutoWinner decides the AUTO result from the FUEL each HUB counted, which is
// upstream's handleAutoWinner rule.
//
// A HUB with no counter on it counts nothing, so on a half field any FUEL in AUTO takes
// the advantage and none at all is a coin flip -- the real tie-break applied to an
// opponent who scored nothing. There is deliberately no invented opponent score to beat;
// a coach who wants the driver to lose AUTO has the forced modes for that.
func (arena *Arena) countedAutoWinner() hardware.Alliance {
	redHub, blueHub := arena.hubs()
	redAutoFuel := redHub.GetShiftCount(game.ShiftAuto, true)
	blueAutoFuel := blueHub.GetShiftCount(game.ShiftAuto, true)

	if redAutoFuel == blueAutoFuel {
		return coinFlipAlliance()
	}
	if redAutoFuel > blueAutoFuel {
		return hardware.AllianceRed
	}
	return hardware.AllianceBlue
}

// coinFlipAlliance resolves to a concrete alliance. A real field breaks an AUTO tie by
// selecting one, so AllianceNone is never a valid result.
func coinFlipAlliance() hardware.Alliance {
	if rand.Intn(2) == 0 {
		return hardware.AllianceRed
	}
	return hardware.AllianceBlue
}

// currentShift is the REBUILT 2026 shift the match is in. The shift spans the whole match,
// as upstream models it: AUTO and post-match are shifts of their own, and anything that is
// not a shift -- idle, the pause between AUTO and teleop -- is game.ShiftCount.
func (arena *Arena) currentShift(matchTimeSec float64) game.Shift {
	switch arena.MatchState {
	case AutoPeriod:
		return game.ShiftAuto
	case TeleopPeriod:
		teleopStart := game.GetDurationToTeleopStart().Seconds()
		return teleopShift(int(float64(game.MatchTiming.TeleopDurationSec) - (matchTimeSec - teleopStart)))
	case PostMatch:
		return game.ShiftPostMatch
	default:
		return game.ShiftCount
	}
}

// teleopShift returns the REBUILT 2026 shift for the given remaining teleop seconds.
// Boundaries are derived from the shift durations rather than hardcoded, so a change to
// those constants moves the boundaries with them.
func teleopShift(remaining int) game.Shift {
	endgame := game.MatchTiming.EndgameDurationSec
	shift := game.MatchTiming.ShiftDurationSec

	switch {
	case remaining > endgame+4*shift:
		return game.ShiftTransition
	case remaining > endgame+3*shift:
		return game.Shift1
	case remaining > endgame+2*shift:
		return game.Shift2
	case remaining > endgame+shift:
		return game.Shift3
	case remaining > endgame:
		return game.Shift4
	default:
		return game.ShiftEndgame
	}
}

// shiftChangeSounds reports whether entering the given shift should sound the change cue.
//
// The four HUB handovers only. Entering ShiftTransition is teleop beginning, which "resume"
// already marks, and ShiftEndgame has "warning" three seconds ahead of it; sounding
// those again would stack two cues on one moment. ShiftAuto and ShiftPostMatch are match
// start and end, covered by "start" and "end".
//
// That leaves Shift1 through Shift4 -- the same four boundaries the Hub lights pulse ahead of.
func shiftChangeSounds(shift game.Shift) bool {
	switch shift {
	case game.Shift1, game.Shift2, game.Shift3, game.Shift4:
		return true
	default:
		return false
	}
}

// stationOrder is the alliance stations in a fixed order, for anything that needs to walk
// them the same way twice.
var stationOrder = []string{"R1", "R2", "R3", "B1", "B2", "B3"}

// setMatchTeam records a station's team on the current match.
func (arena *Arena) setMatchTeam(station string, teamId int) {
	switch station {
	case "R1":
		arena.CurrentMatch.Red1 = teamId
	case "R2":
		arena.CurrentMatch.Red2 = teamId
	case "R3":
		arena.CurrentMatch.Red3 = teamId
	case "B1":
		arena.CurrentMatch.Blue1 = teamId
	case "B2":
		arena.CurrentMatch.Blue2 = teamId
	case "B3":
		arena.CurrentMatch.Blue3 = teamId
	}
}
