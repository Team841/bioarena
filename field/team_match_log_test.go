package field

import (
	"encoding/csv"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/team841/bioarena/model"
	"github.com/team841/bioarena/network"
)

// Logs must land in logs/, not static/logs/. Upstream writes them under static so they
// are downloadable from the web UI, but that directory is served without authentication
// and is copied wholesale by the deploy step, which pushed the dev machine's accumulated
// test-match logs to the Pi on every deploy.
func TestTeamMatchLogWritesOutsideStatic(t *testing.T) {
	baseDir := t.TempDir()
	original := model.BaseDir
	model.BaseDir = baseDir
	defer func() { model.BaseDir = original }()

	match := &model.Match{Type: model.Test, ShortName: "T", LongName: "Test Match"}
	var wifiStatus network.TeamWifiStatus

	matchLog, err := NewTeamMatchLog(254, match, &wifiStatus)
	assert.Nil(t, err)
	defer matchLog.logFile.Close()

	entries, err := os.ReadDir(filepath.Join(baseDir, "logs"))
	assert.Nil(t, err)
	assert.Len(t, entries, 1)
	assert.Contains(t, entries[0].Name(), "254")

	// Nothing should have been written under static/.
	_, err = os.Stat(filepath.Join(baseDir, "static", "logs"))
	assert.True(t, os.IsNotExist(err), "logs were written under static/")
}

func TestTeamMatchLogWritesStationSnapshotWithDsReportedStatus(t *testing.T) {
	oldBaseDir := model.BaseDir
	model.BaseDir = t.TempDir()
	t.Cleanup(func() { model.BaseDir = oldBaseDir })

	match := &model.Match{Type: model.Qualification, ShortName: "Q1"}
	teamMatchLog, err := NewTeamMatchLog(254, match, nil)
	assert.Nil(t, err)
	station := &AllianceStation{
		Ethernet: true,
		Team:     &model.Team{Id: 254},
	}
	station.setDsConn(
		&DriverStationConnection{
			TeamId:                254,
			AllianceStation:       "R1",
			DsLinked:              true,
			RadioLinked:           true,
			RioLinked:             true,
			RobotLinked:           true,
			Auto:                  true,
			Enabled:               true,
			BatteryVoltage:        12.5,
			MissedPacketCount:     7,
			DsRobotTripTimeMs:     11,
			DsReportedStatusValid: true,
			DsReportedAuto:        true,
			DsReportedTeleop:      false,
			DsReportedDisabled:    false,
			DsReportedEnabled:     true,
		},
	)
	teamMatchLog.LogStationSnapshot(1.25, station, "R1")
	teamMatchLog.Close()

	records := readTeamMatchLogRecords(t, teamMatchLog.logFile.Name())
	header := records[0]
	row := records[1]
	headerMap := headerIndexMap(header)

	assert.Equal(t, "ethernetConnected", header[len(header)-6])
	assert.Equal(t, "dsReportedStatusValid", header[len(header)-5])
	assert.Equal(t, "dsReportedAuto", header[len(header)-4])
	assert.Equal(t, "dsReportedTeleop", header[len(header)-3])
	assert.Equal(t, "dsReportedDisabled", header[len(header)-2])
	assert.Equal(t, "dsReportedEnabled", header[len(header)-1])
	assert.Equal(t, "true", row[headerMap["ethernetConnected"]])
	assert.Equal(t, "true", row[headerMap["dsReportedStatusValid"]])
	assert.Equal(t, "true", row[headerMap["dsReportedAuto"]])
	assert.Equal(t, "false", row[headerMap["dsReportedTeleop"]])
	assert.Equal(t, "false", row[headerMap["dsReportedDisabled"]])
	assert.Equal(t, "true", row[headerMap["dsReportedEnabled"]])
}

func TestTeamMatchLogWritesSnapshotWithoutDsConnection(t *testing.T) {
	oldBaseDir := model.BaseDir
	model.BaseDir = t.TempDir()
	t.Cleanup(func() { model.BaseDir = oldBaseDir })

	match := &model.Match{Type: model.Qualification, ShortName: "Q1"}
	teamMatchLog, err := NewTeamMatchLog(254, match, nil)
	assert.Nil(t, err)
	station := &AllianceStation{
		Ethernet: false,
		Team:     &model.Team{Id: 254},
	}
	station.EStop.Store(true)
	station.AStop.Store(true)
	teamMatchLog.LogStationSnapshot(2.5, station, "B3")
	teamMatchLog.Close()

	records := readTeamMatchLogRecords(t, teamMatchLog.logFile.Name())
	row := records[1]
	headerMap := headerIndexMap(records[0])
	assert.Equal(t, "254", row[headerMap["teamId"]])
	assert.Equal(t, "B3", row[headerMap["allianceStation"]])
	assert.Equal(t, "false", row[headerMap["dsLinked"]])
	assert.Equal(t, "true", row[headerMap["emergencyStop"]])
	assert.Equal(t, "true", row[headerMap["autonomousStop"]])
	assert.Equal(t, "false", row[headerMap["dsReportedStatusValid"]])
}

func TestArenaContinuouslyLogsAfterDsDisconnect(t *testing.T) {
	arena := setupTestArena(t)
	oldBaseDir := model.BaseDir
	model.BaseDir = t.TempDir()
	t.Cleanup(func() { model.BaseDir = oldBaseDir })

	plc := &FakePlc{isEnabled: true}
	plc.blueEthernetConnected[2] = true
	arena.Plc = plc
	arena.Database.CreateTeam(&model.Team{Id: 254})
	assert.Nil(t, arena.assignTeam(254, "B3"))
	for _, allianceStation := range arena.AllianceStations {
		allianceStation.Bypass.Store(true)
		allianceStation.aStopReset = true
	}
	arena.AllianceStations["B3"].Bypass.Store(false)
	arena.AllianceStations["B3"].setDsConn(
		&DriverStationConnection{
			TeamId:          254,
			AllianceStation: "B3",
			DsLinked:        true,
			RobotLinked:     true,
			lastPacketTime:  time.Now(),
		},
	)

	assert.Nil(t, arena.StartMatch())
	arena.Update()
	arena.MatchStartTime = time.Now().Add(-time.Second)
	arena.lastTeamLogTime = time.Time{}
	arena.Update()
	logFilename := arena.AllianceStations["B3"].TeamMatchLog.logFile.Name()

	arena.AllianceStations["B3"].setDsConn(nil)
	plc.blueEthernetConnected[2] = false
	arena.lastTeamLogTime = time.Unix(0, 0)
	arena.Update()

	arena.closeTeamMatchLogs()
	records := readTeamMatchLogRecords(t, logFilename)
	assert.GreaterOrEqual(t, len(records), 3)
	headerMap := headerIndexMap(records[0])
	connectedRow := records[len(records)-2]
	disconnectedRow := records[len(records)-1]
	assert.Equal(t, "true", connectedRow[headerMap["dsLinked"]])
	assert.Equal(t, "true", connectedRow[headerMap["ethernetConnected"]])
	assert.Equal(t, "false", disconnectedRow[headerMap["dsLinked"]])
	assert.Equal(t, "false", disconnectedRow[headerMap["ethernetConnected"]])

	files, err := filepath.Glob(filepath.Join(model.BaseDir, LogsDir, "*_Match_*_254.csv"))
	assert.Nil(t, err)
	assert.Len(t, files, 1)
}

func readTeamMatchLogRecords(t *testing.T, filename string) [][]string {
	t.Helper()
	file, err := os.Open(filename)
	assert.Nil(t, err)
	defer file.Close()

	records, err := csv.NewReader(file).ReadAll()
	assert.Nil(t, err)
	return records
}

func headerIndexMap(header []string) map[string]int {
	headerMap := make(map[string]int)
	for i, columnName := range header {
		headerMap[columnName] = i
	}
	return headerMap
}
