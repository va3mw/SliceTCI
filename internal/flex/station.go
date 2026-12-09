package flex

import (
	"strings"
	"time"
)

// StationName is how SliceTCI appears when it runs its own station.
const StationName = "SliceTCI"

// OwnStationWait is how long after connecting we wait for SmartSDR or a
// Maestro to be listed before registering a station of our own.
var OwnStationWait = 2 * time.Second

// SetOwnStation controls running without SmartSDR. clientID is the id the
// radio gave us last time ("" the first time); enabled reports whether the
// user turned the feature on; saved receives a new id to remember. Set it
// before Connect.
func (r *Radio) SetOwnStation(enabled func() (on bool, clientID string), saved func(clientID string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ownEnabled, r.ownSaved = enabled, saved
}

// maybeOwnStation registers SliceTCI as a GUI client when the user allows it
// and no other station is on the radio. An existing station always wins.
func (r *Radio) maybeOwnStation(epoch uint64) {
	r.mu.Lock()
	enabled, saved := r.ownEnabled, r.ownSaved
	r.mu.Unlock()
	if enabled == nil {
		return
	}
	on, id := enabled()
	r.mu.Lock()
	ok := on && r.connected && r.Epoch() == epoch && r.boundHandle == 0 && !r.ownStation
	for _, st := range r.stations {
		if st.ClientID != "" {
			ok = false
		}
	}
	r.mu.Unlock()
	if !ok {
		return
	}
	r.log.Info("no SmartSDR or Maestro on the radio: registering SliceTCI as its own station")
	cmd := "client gui"
	if id != "" {
		cmd += " " + id
	}
	r.Command(cmd, func(code uint32, msg string) {
		if code != 0 {
			r.log.Error("the radio would not register SliceTCI as a station")
			return
		}
		r.mu.Lock()
		r.ownStation = true
		r.boundHandle, r.boundName = r.myHandle, StationName
		r.mu.Unlock()
		if newID, _, _ := strings.Cut(msg, "|"); newID != "" && newID != id && saved != nil {
			saved(newID)
		}
		r.Command("client station "+StationName, nil)
		r.notify()
	})
}

// TryOwnStation runs the own-station check now, for a setting turned on while
// connected.
func (r *Radio) TryOwnStation() { r.maybeOwnStation(r.Epoch()) }

// Transmitting reports whether the radio is keyed, without copying state.
func (r *Radio) Transmitting() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.il.Transmitting()
}
