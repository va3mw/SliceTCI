package main

import (
	"strings"
	"testing"
	"time"

	"github.com/va3mw/SliceTCI/internal/bridge"
	"github.com/va3mw/SliceTCI/internal/config"
	"github.com/va3mw/SliceTCI/internal/flex"
)

func TestReportHidesPrivateDetails(t *testing.T) {
	const serial = "1234-5678-6600-9012"
	d := reportData{User: "someuser", Computer: "SHACKPC", Profile: "Cottage", Status: bridge.Status{
		Config: config.Config{RadioIP: "192.168.7.30", RadioSerial: serial, Station: "UpstairsPC", Options: config.Options{ProtocolName: "ExpertSDR3"}},
		Radio: flex.Snapshot{Connected: true, IP: "192.168.7.30", Model: "FLEX-6600M", Nickname: "Lake Rig", Callsign: "N0CALL",
			Stations: []flex.Station{{Program: "SmartSDR-Win", Name: "UpstairsPC", ClientID: "ABCDEF01-2345-6789-ABCD-EF0123456789"}}},
		Radios:   []flex.RadioInfo{{Serial: serial, Model: "FLEX-6600M", Nickname: "Lake Rig", Callsign: "N0CALL", IP: "192.168.7.30", Version: "4.1.5.39", Status: "Available", Stations: "UpstairsPC,Garage"}},
		Channels: []bridge.ChannelStatus{{Slice: "A", Port: 50001, DAX: 1, Listening: true, Mode: "DIGU", Error: "listen 192.168.7.20: in use"}},
	}}
	r := d.report(time.Now())
	r.Logs = []string{"10:00:00.000 INFO    flex       lake rig N0CALL " + serial + " 192.168.7.30 UpstairsPC garage shackpc",
		`10:00:01.000 INFO    app        settings in C:\Users\someuser\AppData\Roaming\SliceTCI client_id ABCDEF01-2345-6789-ABCD-EF0123456789`}
	got := r.Text()
	low := strings.ToLower(got)
	for _, private := range []string{serial, "192.168.", "lake rig", "n0call", "upstairspc", "garage", "someuser", "shackpc", "cottage", "abcdef01"} {
		if strings.Contains(low, private) {
			t.Errorf("the report shows %q", private)
		}
	}
	for _, useful := range []string{"FLEX-6600M", "firmware 4.1.5.39", "[network 1, radio]", "SmartSDR-Win", "slice A on TCI port 50001, DAX 1: listening: yes", "in use"} {
		if !strings.Contains(got, useful) {
			t.Errorf("the report lacks %q", useful)
		}
	}
	if t.Failed() {
		t.Log(got)
	}
}
