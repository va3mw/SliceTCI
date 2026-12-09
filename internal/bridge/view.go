package bridge

import (
	"time"

	"github.com/va3mw/SliceTCI/internal/flex"
	"github.com/va3mw/SliceTCI/internal/tci"
)

// view is what a TCI client sees for transceiver 0 of a channel. Each
// channel keeps the last view it sent and pushes only the differences.
type view struct {
	Present   bool
	SliceIdx  int
	Freq      int64
	Mode      string // TCI name
	FLo, FHi  int
	TRX       bool
	Tune      bool
	Drive     int
	TuneDrive int
	TXEnable  bool
	RITOn     bool
	RIT       int
	XITOn     bool
	XIT       int
	Split     bool
	TXFreq    int64 // VFO B while split is on
	CWSpeed   int
}

// vfoB is what TCI channel B shows: the TX frequency in split, else VFO A.
func (v view) vfoB() int64 {
	if v.Split {
		return v.TXFreq
	}
	return v.Freq
}

func computeView(s *flex.Snapshot, letter string) view {
	v := view{SliceIdx: -1, CWSpeed: s.TX.CWSpeed}
	sl, ok := s.SliceByLetter(letter)
	if !s.Connected || !ok {
		return v
	}
	v.Present = true
	v.SliceIdx = sl.Index
	v.Freq = sl.FreqHz
	v.Mode = tci.FlexToTCI(sl.Mode)
	v.FLo, v.FHi = sl.FilterLo, sl.FilterHi
	v.RITOn, v.RIT, v.XITOn, v.XIT = sl.RITOn, sl.RITFreq, sl.XITOn, sl.XITFreq
	v.Drive, v.TuneDrive = s.TX.RFPower, s.TX.TunePower
	v.TXEnable = s.TxEnabled()
	v.Tune = sl.TX && s.TX.Tune
	v.TRX = sl.TX && s.OurStationTransmitting() && !s.TX.Tune
	return v
}

// viewOf is computeView plus the channel's split slice and the transmit
// limits of an own station.
func (ch *Channel) viewOf(s *flex.Snapshot, sp splitState, canTX bool) view {
	v := computeView(s, ch.cfg.Slice)
	if !v.Present {
		return v
	}
	if sp.on {
		if tx, ok := sliceByIndex(s, sp.idx); ok {
			v.Split, v.TXFreq = true, tx.FreqHz
			v.Tune = tx.TX && s.TX.Tune
			v.TRX = tx.TX && s.OurStationTransmitting() && !s.TX.Tune
		}
	}
	if s.OwnStation && !canTX {
		v.TXEnable = false
	}
	return v
}

// holdAbsent is the view to show while the slice is not reported open. The
// radio can drop a slice from our snapshot for a fraction of a second while
// Maestro/SmartSDR reshuffles TX assignment (seen at WSJT-X startup: Slice A
// "not open" then back 150 ms later). A zeroed view would push vfo 0 to the
// client, which WSJT-X rejects as "frequency is OOB". Keep the last known
// frequency, mode, filter, offsets and drive; only the transmit state drops.
func holdAbsent(last view) view {
	v := last
	v.Present = false
	v.SliceIdx = -1
	v.TXEnable = false
	v.TRX = false
	v.Tune = false
	return v
}

// pin holds an optimistic value we already echoed to clients. Until the radio
// reports the same value (or the pin expires) the radio's older value is not
// pushed, which avoids the stale-echo oscillation seen in other servers.
// base is the radio's value when the pin was set: a report that differs from
// both means the radio moved somewhere else, and the client must be told
// once the pin expires.
type pin struct {
	val   any
	base  any
	until time.Time
}

const pinHold = 1500 * time.Millisecond

// pinnable lists the view fields a set command can pin, by pin key. The keys
// are the TCI command names, except "freq" (set by both VFO and DDS) and
// "mode" (MODULATION).
var pinnable = map[string]struct {
	get func(v *view) any
	set func(v *view, x any)
}{
	"freq":       {func(v *view) any { return v.Freq }, func(v *view, x any) { v.Freq = x.(int64) }},
	"mode":       {func(v *view) any { return v.Mode }, func(v *view, x any) { v.Mode = x.(string) }},
	"trx":        {func(v *view) any { return v.TRX }, func(v *view, x any) { v.TRX = x.(bool) }},
	"tune":       {func(v *view) any { return v.Tune }, func(v *view, x any) { v.Tune = x.(bool) }},
	"split":      {func(v *view) any { return v.Split }, func(v *view, x any) { v.Split = x.(bool) }},
	"txfreq":     {func(v *view) any { return v.TXFreq }, func(v *view, x any) { v.TXFreq = x.(int64) }},
	"drive":      {func(v *view) any { return v.Drive }, func(v *view, x any) { v.Drive = x.(int) }},
	"tune_drive": {func(v *view) any { return v.TuneDrive }, func(v *view, x any) { v.TuneDrive = x.(int) }},
}

// applyPins overrides v with live pins. It returns true when a pin is hiding
// a radio value that is neither the pinned value nor the value from before
// the set.
func applyPins(v *view, pins map[string]pin) (moved bool) {
	now := time.Now()
	for key, p := range pins {
		f := pinnable[key]
		cur := f.get(v)
		if cur == p.val || now.After(p.until) {
			delete(pins, key)
			continue
		}
		if cur != p.base {
			moved = true
		}
		f.set(v, p.val)
	}
	return moved
}

func freqLines(f int64) []string {
	return []string{tci.Fmt("vfo", 0, 0, f), tci.Fmt("vfo", 0, 1, f), tci.Fmt("dds", 0, f)}
}

// diff returns the TCI lines needed to move a client from old to new.
// full=true sends everything.
func diff(old, cur view, full bool) []string {
	var out []string
	if full || old.Freq != cur.Freq {
		out = append(out, tci.Fmt("vfo", 0, 0, cur.Freq))
	}
	if full || old.vfoB() != cur.vfoB() {
		out = append(out, tci.Fmt("vfo", 0, 1, cur.vfoB()))
	}
	if full || old.Freq != cur.Freq {
		out = append(out, tci.Fmt("dds", 0, cur.Freq))
	}
	if full {
		out = append(out, tci.Fmt("if", 0, 0, 0), tci.Fmt("if", 0, 1, 0))
	}
	if (full || old.Mode != cur.Mode) && cur.Mode != "" {
		out = append(out, tci.Fmt("modulation", 0, cur.Mode))
	}
	if full || old.FLo != cur.FLo || old.FHi != cur.FHi {
		out = append(out, tci.Fmt("rx_filter_band", 0, cur.FLo, cur.FHi))
	}
	if full || old.TXEnable != cur.TXEnable {
		out = append(out, tci.Fmt("tx_enable", 0, cur.TXEnable))
	}
	if full || old.TRX != cur.TRX {
		out = append(out, tci.Fmt("trx", 0, cur.TRX))
	}
	if full || old.Tune != cur.Tune {
		out = append(out, tci.Fmt("tune", 0, cur.Tune))
	}
	if full || old.Drive != cur.Drive {
		out = append(out, tci.Fmt("drive", 0, cur.Drive))
	}
	if full || old.TuneDrive != cur.TuneDrive {
		out = append(out, tci.Fmt("tune_drive", 0, cur.TuneDrive))
	}
	if full || old.Split != cur.Split {
		out = append(out, tci.Fmt("split_enable", 0, cur.Split))
	}
	if !full && old.CWSpeed != cur.CWSpeed && cur.CWSpeed > 0 {
		out = append(out, speedLines(cur.CWSpeed)...)
	}
	if full || old.RITOn != cur.RITOn {
		out = append(out, tci.Fmt("rit_enable", 0, cur.RITOn))
	}
	if full || old.RIT != cur.RIT {
		out = append(out, tci.Fmt("rit_offset", 0, cur.RIT))
	}
	if full || old.XITOn != cur.XITOn {
		out = append(out, tci.Fmt("xit_enable", 0, cur.XITOn))
	}
	if full || old.XIT != cur.XIT {
		out = append(out, tci.Fmt("xit_offset", 0, cur.XIT))
	}
	return out
}
