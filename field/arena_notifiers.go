// Copyright 2018 Team 254. All Rights Reserved.
// Portions Copyright Team 841. All Rights Reserved.
// Author: pat@patfairbank.com (Patrick Fairbank)
//
// Contains configuration of the publish-subscribe notifiers that allow the arena to push updates to websocket clients.

package field

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/team841/bioarena/game"
	"github.com/team841/bioarena/hardware"
	"github.com/team841/bioarena/model"
	"github.com/team841/bioarena/network"
	"github.com/team841/bioarena/websocket"
)

// faultDescription renders a stored hardware.FaultKind for the web UI,
// returning "" for a healthy input so the JavaScript can test it directly.
func faultDescription(kind uint32) string {
	if hardware.FaultKind(kind) == hardware.FaultNone {
		return ""
	}
	return hardware.FaultKind(kind).String()
}

type ArenaNotifiers struct {
	ArenaStatusNotifier *websocket.Notifier
	MatchLoadNotifier   *websocket.Notifier
	MatchTimeNotifier   *websocket.Notifier
	MatchTimingNotifier *websocket.Notifier
	PlaySoundNotifier   *websocket.Notifier
	// HubScoreNotifier carries the FUEL tallies. Separate from arenaStatus, which goes out
	// every 500ms: half a second between a shot and the tally moving is visible, and the
	// counter feed is specified to put it on screen inside 350ms. Fired on change instead,
	// which costs nothing between shots.
	HubScoreNotifier *websocket.Notifier
	// StationAlertsNotifier carries the driver station alerts and nothing else, for the
	// audience display. That display is unauthenticated and arenaStatus carries each
	// team's WPA key, so it cannot simply subscribe to arenaStatus. Fired on change.
	StationAlertsNotifier *websocket.Notifier
}

// StationAlert is one driver station alert, from the point of view of the station where the
// laptop is physically plugged in -- which is where someone has to walk to fix it.
type StationAlert struct {
	Station string // Where the laptop is plugged in.
	// "TeamMismatch": the laptop is for a team not in this match.
	// "MoveToStation": the laptop belongs at Target.
	Kind   string
	Target string // For MoveToStation, the station the laptop belongs at.
	TeamId int    // For MoveToStation, the team registered at Target.
}

type MatchTimeMessage struct {
	MatchState
	MatchTimeSec int
	// Which HUBs would credit a FUEL arriving now, for the field banner. Carried on the
	// clock rather than on arenaStatus because every shift boundary falls on a whole
	// second, which is exactly when this notifier fires -- so the banner changes with the
	// field instead of up to half a second after it.
	HubShift      string
	RedHubActive  bool
	BlueHubActive bool
	InShift       bool
}

// allianceStationView is a JSON-safe projection of AllianceStation.
// AllianceStation uses atomic.Bool for EStop/AStop/Bypass, which serializes as {} in JSON.
// This struct materialises those values so the JavaScript UI receives correct booleans.
type allianceStationView struct {
	DsConn     *DriverStationConnection
	Ethernet   bool
	AStop      bool
	EStop      bool
	Bypass     bool
	Team       *model.Team
	WifiStatus network.TeamWifiStatus
	// EStopFault describes a dual-channel wiring fault on this station's e-stop,
	// or is empty when the wiring reads healthy. A faulted station also has
	// EStop set, so a UI that ignores this field still shows the stop.
	EStopFault string
	// PortLinked is whether this station's driver station port has link, from the switch.
	// Meaningless unless StationLinksKnown is set on the enclosing message.
	PortLinked bool
	// TeamMismatch and MoveToStation are the driver station alerts; see AllianceStation.
	TeamMismatch  bool
	MoveToStation string
}

// Instantiates notifiers and configures their message producing methods.
func (arena *Arena) configureNotifiers() {
	arena.ArenaStatusNotifier = websocket.NewNotifier("arenaStatus", arena.generateArenaStatusMessage)
	arena.MatchLoadNotifier = websocket.NewNotifier("matchLoad", arena.GenerateMatchLoadMessage)
	arena.MatchTimeNotifier = websocket.NewNotifier("matchTime", arena.generateMatchTimeMessage)
	arena.MatchTimingNotifier = websocket.NewNotifier("matchTiming", arena.generateMatchTimingMessage)
	arena.PlaySoundNotifier = websocket.NewNotifier("playSound", nil)
	arena.HubScoreNotifier = websocket.NewNotifier("hubScore", arena.generateHubScoreMessage)
	arena.StationAlertsNotifier = websocket.NewNotifier("stationAlerts", arena.generateStationAlertsMessage)
}

func (arena *Arena) generateArenaStatusMessage() any {
	startErr := arena.checkCanStartMatch()
	stationViews := make(map[string]allianceStationView, len(arena.AllianceStations))
	for k, as := range arena.AllianceStations {
		stationViews[k] = allianceStationView{
			DsConn:     as.DsConn(),
			Ethernet:   as.Ethernet,
			AStop:      as.AStop.Load(),
			EStop:      as.EStop.Load(),
			Bypass:     as.Bypass.Load(),
			Team:       as.Team,
			WifiStatus: as.WifiStatus,
			EStopFault: faultDescription(as.EStopFault.Load()),
			PortLinked: as.PortLinked.Load(),

			TeamMismatch:  as.TeamMismatch,
			MoveToStation: as.MoveToStation,
		}
	}
	return &struct {
		MatchId          int
		AllianceStations map[string]allianceStationView
		MatchState
		CanStartMatch bool
		// StartBlockers is why the match cannot start, one entry per banner under Match
		// Play's controls, or empty when it can. Station is set when the entry is about one
		// station.
		StartBlockers         []StartBlocker
		AccessPointStatus     string
		SwitchStatus          string
		PlcIsHealthy          bool
		FieldEStop            bool
		PlcArmorBlockStatuses map[string]bool
		GpioFieldEStopActive  bool
		GpioFieldEStopFault   string
		// FieldEStopMonitored distinguishes a healthy button from no button at all. The
		// noop panel reports StopOK forever, so without this the badge reads the same
		// whether the field e-stop is working or was never configured.
		FieldEStopMonitored bool
		// Per-alliance e-stop panel reachability, in the access point's and switch's
		// vocabulary so the badges share their colours. DISABLED when no panel is
		// configured for that alliance.
		RedPanelStatus    string
		BluePanelStatus   string
		StationLinksKnown bool
		// HubCounterStatus is ONLINE, OFFLINE, or NOT CONFIGURED. Only the reachability
		// rides arenaStatus; the tallies themselves go out on hubScore, which fires on
		// change rather than every 500ms.
		HubCounterStatus string
	}{
		arena.CurrentMatch.Id,
		stationViews,
		arena.MatchState,
		startErr == nil,
		startBlockers(startErr),
		arena.accessPoint.Status,
		arena.teamNetwork.GetStatus(),
		arena.Plc.IsHealthy(),
		arena.Plc.GetFieldEStop(),
		arena.Plc.GetArmorBlockStatuses(),
		arena.fieldEStopActive.Load(),
		faultDescription(arena.fieldEStopFault.Load()),
		arena.fieldEStopMonitored.Load(),
		arena.panelStatus("red"),
		arena.panelStatus("blue"),
		arena.stationLinksKnown.Load(),
		arena.HubCounterStatus(),
	}
}

func (arena *Arena) GenerateMatchLoadMessage() any {
	teams := make(map[string]*model.Team)
	for station, allianceStation := range arena.AllianceStations {
		teams[station] = allianceStation.Team
	}

	matchResult, _ := arena.Database.GetMatchResultForMatch(arena.CurrentMatch.Id)
	isReplay := matchResult != nil

	return &struct {
		Match             *model.Match
		AllowSubstitution bool
		IsReplay          bool
		Teams             map[string]*model.Team
		AutoWinnerMode    string
	}{
		arena.CurrentMatch,
		arena.CurrentMatch.ShouldAllowSubstitution(),
		isReplay,
		teams,
		arena.AutoWinnerMode.String(),
	}
}

func (arena *Arena) generateMatchTimeMessage() any {
	shiftName, redActive, blueActive, inShift := arena.activeHubs(time.Now())
	return MatchTimeMessage{
		MatchState:    arena.MatchState,
		MatchTimeSec:  int(arena.MatchTimeSec()),
		HubShift:      shiftName,
		RedHubActive:  redActive,
		BlueHubActive: blueActive,
		InShift:       inShift,
	}
}

func (arena *Arena) generateMatchTimingMessage() any {
	return &game.MatchTiming
}

// panelStatus reports the reachability of the e-stop panel for one alliance, or DISABLED
// when none is configured. Panels are identified by what they report about themselves
// rather than by position in EStopPanels, which carries no order.
func (arena *Arena) panelStatus(alliance string) string {
	for _, panel := range arena.EStopPanels {
		reporter, ok := panel.(hardware.PanelStatusReporter)
		if ok && reporter.Alliance() == alliance {
			return reporter.Status()
		}
	}
	return hardware.PanelStatusDisabled
}

// currentStationAlerts lists the active driver station alerts in station order. The caller holds arena.mu,
// which guards the alert fields. A station that is bypassed or stopped has its alerts hidden, as upstream does,
// since nobody needs to act on them then.
func (arena *Arena) currentStationAlerts() []StationAlert {
	alerts := []StationAlert{}
	for _, station := range stationOrder {
		as := arena.AllianceStations[station]
		if as.Bypass.Load() || as.EStop.Load() || as.AStop.Load() {
			continue
		}
		if as.TeamMismatch {
			alerts = append(alerts, StationAlert{Station: station, Kind: "TeamMismatch"})
		} else if as.MoveToStation != "" {
			alert := StationAlert{Station: station, Kind: "MoveToStation", Target: as.MoveToStation}
			if target := arena.AllianceStations[as.MoveToStation]; target != nil && target.Team != nil {
				alert.TeamId = target.Team.Id
			}
			alerts = append(alerts, alert)
		}
	}
	return alerts
}

// notifyStationAlertsIfChanged publishes the station alerts when they differ from the last ones published. Called
// from Update with arena.mu held. The alerts are published through an atomic snapshot because a new websocket
// client reads the message producer without the arena lock.
func (arena *Arena) notifyStationAlertsIfChanged() {
	alerts := arena.currentStationAlerts()
	if previous := arena.stationAlerts.Load(); previous != nil && slices.Equal(*previous, alerts) {
		return
	}
	arena.stationAlerts.Store(&alerts)
	arena.StationAlertsNotifier.Notify()
}

func (arena *Arena) generateStationAlertsMessage() any {
	alerts := []StationAlert{}
	if snapshot := arena.stationAlerts.Load(); snapshot != nil {
		alerts = *snapshot
	}
	return &struct{ Alerts []StationAlert }{alerts}
}

// StartBlocker is one reason the match cannot start, as Match Play shows it.
type StartBlocker struct {
	Station string // The station it is about, or "" for one about the whole field.
	Reason  string
}

// startBlockers renders a checkCanStartMatch error as Match Play's banners: one per station when stations are not
// ready, otherwise one for the error. Empty when the match can start.
func startBlockers(err error) []StartBlocker {
	blockers := []StartBlocker{}
	if err == nil {
		return blockers
	}
	var notReady stationsNotReadyError
	if errors.As(err, &notReady) {
		for _, station := range notReady {
			blockers = append(blockers, StartBlocker{Station: station.Station, Reason: capitalize(station.Reason)})
		}
		return blockers
	}
	return append(blockers, StartBlocker{Reason: startReason(err)})
}

// startReason renders a start error for a banner, with its "cannot start match" preamble dropped, since the
// disabled Start button above it already says that.
func startReason(err error) string {
	reason := strings.TrimPrefix(err.Error(), "cannot start match")
	for _, joiner := range []string{": ", " while ", " until ", " if "} {
		if trimmed, found := strings.CutPrefix(reason, joiner); found {
			reason = trimmed
			break
		}
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return err.Error()
	}
	return capitalize(reason)
}

func capitalize(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}
