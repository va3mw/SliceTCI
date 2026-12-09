package bridge

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/va3mw/SliceTCI/internal/config"
	"github.com/va3mw/SliceTCI/internal/flex"
)

// Running without SmartSDR: SliceTCI is its own station, so it must open its
// own slices, and nothing else guards the antenna or power. Transmit stays
// off until the operator names a TX antenna, and power is never above the
// limit they set.

// ownSliceDelay gives the radio time to restore slices it remembers for us.
var ownSliceDelay = 1500 * time.Millisecond

func (b *Bridge) ownLimits() (antenna string, power int) {
	b.cfg.Read(func(c *config.Config) { antenna, power = c.OwnTXAnt, c.OwnMaxPower })
	return
}

// ownPower caps a requested power while running our own station.
func (b *Bridge) ownPower(own bool, p int) int {
	if _, limit := b.ownLimits(); own && p > limit {
		b.lg.Warn("power %d%% limited to %d%% (own-station limit in Settings)", p, limit)
		return limit
	}
	return p
}

// prepareOwnTX applies the antenna and power limit before keying our own
// station. It does nothing when SmartSDR or a Maestro owns the slices.
func (b *Bridge) prepareOwnTX(s *flex.Snapshot, sl flex.Slice) error {
	if !s.OwnStation {
		return nil
	}
	ant, limit := b.ownLimits()
	if ant == "" {
		return errors.New("receive only: choose a TX antenna under Settings, without SmartSDR")
	}
	set := func(cmd string) error {
		_, err := radioDo(func(cb flex.ReplyFunc) { b.radio.Command(cmd, cb) })
		if err != nil {
			return fmt.Errorf("not keying, the radio refused %q: %w", cmd, err)
		}
		return nil
	}
	// Move the TX flag first: the radio may then restore that band's stored
	// antenna and power. After that always send ours, whatever the cached
	// values say.
	if !sl.TX {
		if err := set(fmt.Sprintf("slice set %d tx=1", sl.Index)); err != nil {
			return err
		}
	}
	if err := set(fmt.Sprintf("slice set %d txant=%s", sl.Index, ant)); err != nil {
		return err
	}
	now := b.radio.Snapshot().TX
	// Never raise power. A radio reporting 0 for a new station gets the
	// operator's limit, unless a client chose 0.
	capped := func(p int) int {
		if p == 0 && !b.ownDrive.Load() {
			return limit
		}
		return min(p, limit)
	}
	if err := set(fmt.Sprintf("transmit set rfpower=%d", capped(now.RFPower))); err != nil {
		return err
	}
	return set(fmt.Sprintf("transmit set tunepower=%d", capped(now.TunePower)))
}

// ensureOwnSlices opens the slices the channels need, A up to the highest
// letter in use.
func (b *Bridge) ensureOwnSlices() {
	b.splitMu.Lock()
	defer b.splitMu.Unlock()
	snap := b.radio.Snapshot()
	if !snap.OwnStation {
		return
	}
	need := 0
	for _, l := range b.channelSlices() {
		if l != "" {
			need = max(need, int(l[0]-'A')+1)
		}
	}
	have := 0
	for _, sl := range snap.Slices {
		if sl.InUse && sl.ClientHandle == snap.BoundHandle {
			have++
		}
	}
	ant, _ := b.ownLimits()
	for ; have < need; have++ {
		args := "freq=14.074000 mode=DIGU"
		if ant != "" {
			args += " txant=" + ant
		}
		sl, err := b.createSlice(args)
		if err != nil {
			b.lg.Error("cannot open a slice on the radio: %v", err)
			return
		}
		b.lg.Info("opened Slice %s", sl.Letter)
	}
}

// ApplyOwnStation acts on a change of the without-SmartSDR setting.
func (b *Bridge) ApplyOwnStation() {
	var on bool
	b.cfg.Read(func(c *config.Config) { on = c.OwnStation })
	snap := b.radio.Snapshot()
	switch {
	case on && snap.Connected && snap.BoundHandle == 0:
		b.radio.TryOwnStation()
	case !on && snap.OwnStation:
		b.releaseAll("without-SmartSDR turned off")
		b.endAllSplits("without-SmartSDR turned off")
		c := b.cfg.Get()
		b.radio.Connect(snap.IP, snap.Model, c.Station)
	}
}
