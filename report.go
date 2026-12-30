package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/va3mw/SliceTCI/internal/bridge"
	"github.com/va3mw/SliceTCI/internal/config"
	"github.com/va3mw/SliceTCI/internal/logx"
	"github.com/va3mw/SliceTCI/internal/redact"
	"github.com/va3mw/SliceTCI/internal/report"
)

const logPrefix = "SliceTCI-"

// CheckVersion looks up the latest release. It never installs anything.
func (a *App) CheckVersion() report.Version {
	v := report.Version{Version: version}
	info, err := fetchRelease(releasesAPI)
	if err != nil {
		a.log.Log(logx.Info, "app", "update check: %v", err)
		return v
	}
	v.Latest, v.Newer = info.Version, newerVersion(info.Version, version)
	return v
}

// CreateReport saves a problem report on this PC and opens it. again is the
// user's answer to whether the problem happened again on this version.
func (a *App) CreateReport(again bool) (report.File, error) {
	d := reportData{Status: a.GetStatus(), Installed: a.GetInstallState().Installed, Profile: config.Profile(),
		User: os.Getenv("USERNAME"), Computer: os.Getenv("COMPUTERNAME")}
	r := d.report(time.Now())
	r.Version, r.Again = a.CheckVersion(), again
	r.Logs, r.Crash = report.ReadLogs(a.log.Dir(), logPrefix, logx.Traffic.String()), report.ReadCrash(a.log.Dir())
	f, err := r.Save()
	if err != nil {
		a.log.Log(logx.Error, "app", "%v", err)
		return f, err
	}
	a.log.Log(logx.Info, "app", "saved a problem report")
	return f, nil
}

type reportData struct {
	Status         bridge.Status
	Installed      bool
	Profile        string // "" for the main copy
	User, Computer string
}

// report describes the settings and status. Everything that comes from the
// settings or the network goes through the redactor.
func (d reportData) report(now time.Time) report.Report {
	s, c, x := d.Status, d.Status.Config, d.Status.Radio
	r := redact.New()
	r.Address(c.RadioIP, "radio")
	r.Address(x.IP, "radio")
	r.Word(d.User, "user")
	r.Word(d.Computer, "computer name")
	r.Word(d.Profile, "profile name")
	r.Word(x.Nickname, "radio name")
	r.Word(x.Callsign, "callsign")
	r.Word(c.RadioSerial, "serial")
	r.Word(c.Station, "station name")
	for _, st := range x.Stations {
		r.Word(st.Name, "station name")
		r.Word(st.ClientID, "client ID")
	}
	for _, i := range s.Radios {
		r.Word(i.Serial, "serial")
		r.Word(i.Nickname, "radio name")
		r.Word(i.Callsign, "callsign")
		for _, n := range strings.Split(i.Stations, ",") {
			r.Word(n, "station name")
		}
	}

	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	yes := report.YesNo
	line("Installed copy:       %s", yes(d.Installed))
	line("Second radio copy:    %s", yes(d.Profile != ""))
	line("Radio connected:      %s; %s at %s; bound to a station: %s", yes(x.Connected), report.Or(r.Text(x.Model), "no model"), report.Or(r.Text(x.IP), "no address"), yes(x.BoundHandle != 0))
	line("Transmit allowed:     %s; inhibited: %s; RF power %d", yes(x.TxEnabled()), yes(x.TX.Inhibit), x.TX.RFPower)
	line("Connect at start:     %s", yes(c.AutoConnect))
	line("TX audio:             float: %s; gain %d dB; level %.3f; now used by: %s", yes(c.TXFloat), c.TXGainDB, s.TXLevel, report.Or(r.Text(s.TXOwner), "nobody"))
	line("Safety unkey:         %d ms; longest transmission %d s", c.UnkeyTimeoutMs, c.MaxTXSeconds)
	line("Protocol name:        %s", r.Text(c.ProtocolName))
	line("Options:              set slice DAX: %s; digital mode on TX: %s; spots: %s", yes(c.SetSliceDAX), yes(c.DigitalOnTX), yes(c.Spots))
	line("\nRadios found:")
	for _, i := range s.Radios {
		// A version looks like an address, so it is not sent through the redactor.
		line("  %s, firmware %s, %s, at %s", r.Text(i.Model), i.Version, r.Text(i.Status), r.Text(i.IP))
	}
	if len(s.Radios) == 0 {
		line("  none")
	}
	line("\nStations on the radio:")
	for _, st := range x.Stations {
		line("  %s", report.Or(r.Text(st.Program), "unknown program"))
	}
	if len(x.Stations) == 0 {
		line("  none")
	}
	line("\nChannels (this radio can use %d):", s.SliceLimit)
	for _, ch := range s.Channels {
		line("  slice %s on TCI port %d, DAX %d: listening: %s; slice present: %s; %d Hz %s; TX slice: %s; audio: %s; %d client(s); error: %s",
			ch.Slice, ch.Port, ch.DAX, yes(ch.Listening), yes(ch.Present), ch.FreqHz, ch.Mode, yes(ch.TXEnable), yes(ch.Audio), len(ch.Clients), report.Or(r.Text(ch.Error), "none"))
	}
	return report.Report{App: "SliceTCI", Hidden: "Serial numbers, call signs, radio, station and computer names, and network addresses were",
		Details: b.String(), Redact: r.Text, Now: now}
}
