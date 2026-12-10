package bridge

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/va3mw/SliceTCI/internal/config"
	"github.com/va3mw/SliceTCI/internal/flex"
)

// Split: TCI has two VFOs per receiver, a FlexRadio has one frequency per
// slice. The operator chooses how VFO B is made: XIT on the receive slice
// (see xit.go), or a second slice that holds the TX flag. For the second, if
// the operator already put TX on a slice no channel serves, that one is
// used; otherwise SliceTCI creates a slice beside the RX slice and removes
// it again when split ends.

// splitState is kept per channel, guarded by Channel.mu.
type splitState struct {
	on     bool
	idx    int    // radio index of the TX slice
	letter string // with handle, tells it apart from a later slice at idx
	handle uint32
	ours   bool  // we created it, so we remove it
	wanted int64 // last VFO B a client asked for

	// XIT method only: idx is then the receive slice itself.
	xit      bool
	pending  int64 // VFO B beyond XIT range; no transmit while set
	prevOn   bool  // XIT as it was before split
	prevFreq int
}

// sliceWait bounds how long a new slice may take to appear.
const sliceWait = 3 * time.Second

func sliceByIndex(s *flex.Snapshot, idx int) (flex.Slice, bool) {
	for _, sl := range s.Slices {
		if sl.InUse && sl.Index == idx && sl.ClientHandle == s.BoundHandle {
			return sl, true
		}
	}
	return flex.Slice{}, false
}

// find returns the split TX slice, if it is still the same one.
func (sp splitState) find(s *flex.Snapshot) (flex.Slice, bool) {
	sl, ok := sliceByIndex(s, sp.idx)
	if !ok || sl.Letter != sp.letter || sl.ClientHandle != sp.handle {
		return flex.Slice{}, false
	}
	return sl, true
}

func (ch *Channel) splitInfo() splitState {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.split
}

// txSlice is the slice this channel transmits on: the split slice, or its own.
func (ch *Channel) txSlice(s *flex.Snapshot) (flex.Slice, bool) {
	rx, ok := s.SliceByLetter(ch.cfg.Slice)
	if !ok {
		return flex.Slice{}, false
	}
	if sp := ch.splitInfo(); sp.on {
		return sp.find(s)
	}
	return rx, true
}

// channelSlices lists the slice letters the channels serve. It reads the
// settings, not the channel list: ApplyChannels holds that lock while a
// stopping channel waits for splitMu.
func (b *Bridge) channelSlices() []string {
	c := b.cfg.Get()
	var out []string
	for i := 0; i < c.ChannelCount; i++ {
		out = append(out, strings.ToUpper(c.Channels[i].Slice))
	}
	return out
}

func (b *Bridge) servedSlice(letter string) bool {
	return slices.Contains(b.channelSlices(), strings.ToUpper(letter))
}

// splitInUse reports whether a channel transmits on the slice in split.
// Called with splitMu held.
func (b *Bridge) splitInUse(idx int) bool {
	ch := b.splitBy[idx]
	if ch == nil {
		return false
	}
	sp := ch.splitInfo()
	return sp.on && sp.idx == idx
}

// sameBand: close enough that retuning the slice for split is expected.
func sameBand(a, b flex.Slice) bool {
	return (a.Pan != "" && a.Pan == b.Pan) || max(a.FreqHz-b.FreqHz, b.FreqHz-a.FreqHz) <= 500_000
}

// radioDo runs a command and waits for the radio to accept it.
func radioDo(send func(flex.ReplyFunc)) (string, error) {
	type res struct {
		code uint32
		msg  string
	}
	done := make(chan res, 1)
	send(func(code uint32, msg string) { done <- res{code, msg} })
	select {
	case r := <-done:
		if r.code != 0 {
			return "", fmt.Errorf("radio error 0x%08X %s", r.code, r.msg)
		}
		return r.msg, nil
	case <-time.After(sliceWait):
		return "", errors.New("no reply from radio")
	}
}

// onAir reports whether anything is transmitting, ours or not. The TX flag
// must not move then.
func (b *Bridge) onAir() bool {
	b.mu.Lock()
	keyed := b.tx != nil
	b.mu.Unlock()
	return keyed || b.radio.Transmitting()
}

// unkeyWait is how long ending split waits for the radio to report that it
// has stopped transmitting. The report lags our unkey.
const unkeyWait = 2 * time.Second

// waitOffAir reports whether the radio is, or shortly becomes, free.
func (b *Bridge) waitOffAir() bool {
	b.mu.Lock()
	keyed := b.tx != nil
	b.mu.Unlock()
	if keyed {
		return false
	}
	for deadline := time.Now().Add(unkeyWait); b.radio.Transmitting(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

// createSlice creates a slice and waits for its status.
func (b *Bridge) createSlice(args string) (flex.Slice, error) {
	msg, err := radioDo(func(cb flex.ReplyFunc) { b.radio.CreateSlice(args, cb) })
	if err != nil {
		return flex.Slice{}, err
	}
	first, _, _ := strings.Cut(msg, "|")
	idx, err := strconv.Atoi(strings.TrimSpace(first))
	if err != nil {
		return flex.Slice{}, fmt.Errorf("unexpected slice create reply %q", msg)
	}
	for deadline := time.Now().Add(sliceWait); ; time.Sleep(20 * time.Millisecond) {
		snap := b.radio.Snapshot()
		for _, sl := range snap.Slices {
			if sl.Index == idx && sl.InUse && sl.Letter != "" && sl.ClientHandle != 0 {
				return sl, nil
			}
		}
		if time.Now().After(deadline) {
			b.radio.RemoveSlice(idx)
			return flex.Slice{}, errors.New("the new slice never appeared")
		}
	}
}

func (b *Bridge) enableSplit(ch *Channel) error {
	b.splitMu.Lock()
	defer b.splitMu.Unlock()
	if ch.splitInfo().on {
		return nil
	}
	if b.keyedOn(ch) {
		return errors.New("cannot change split while transmitting")
	}
	snap := b.radio.Snapshot()
	rx, ok := snap.SliceByLetter(ch.cfg.Slice)
	if !ok {
		return fmt.Errorf("slice %s is not open", ch.cfg.Slice)
	}
	wanted := ch.splitInfo().wanted
	// A VFO B left over from another band must not decide where we transmit.
	if wanted != 0 && max(wanted-rx.FreqHz, rx.FreqHz-wanted) > 500_000 {
		wanted = 0
	}
	if b.cfg.Get().SplitMethod == config.SplitXIT {
		return b.enableXITSplit(ch, rx, wanted)
	}
	b.flushXIT(ch) // left over if the method was just changed
	var tx flex.Slice
	ours := false
	for _, sl := range snap.Slices {
		if sl.InUse && sl.TX && sl.Index != rx.Index && sl.ClientHandle == snap.BoundHandle &&
			!b.servedSlice(sl.Letter) && !b.splitInUse(sl.Index) && sameBand(sl, rx) {
			tx = sl
		}
	}
	if tx.Letter == "" {
		freq := wanted
		if freq == 0 {
			freq = rx.FreqHz
		}
		args := fmt.Sprintf("freq=%.6f mode=%s", float64(freq)/1e6, rx.Mode)
		if rx.Pan != "" {
			args = "pan=" + rx.Pan + " " + args
		}
		// Without txant= the radio may pick another antenna for the new slice.
		if rx.TXAnt != "" {
			args += " txant=" + rx.TXAnt
		}
		sl, err := b.createSlice(args)
		if err != nil {
			return fmt.Errorf("cannot create a TX slice (are all slices in use?): %w", err)
		}
		switch {
		case sl.ClientHandle != snap.BoundHandle:
			b.radio.RemoveSlice(sl.Index)
			return errors.New("the radio gave the new slice to another station")
		case b.servedSlice(sl.Letter):
			b.radio.RemoveSlice(sl.Index)
			return fmt.Errorf("the only free slice is %s, which another TCI channel uses", sl.Letter)
		}
		if rx.TXAnt != "" && sl.TXAnt != rx.TXAnt {
			if _, err := radioDo(func(cb flex.ReplyFunc) {
				b.radio.Command(fmt.Sprintf("slice set %d txant=%s", sl.Index, rx.TXAnt), cb)
			}); err != nil {
				b.radio.RemoveSlice(sl.Index)
				return fmt.Errorf("cannot give the TX slice antenna %s: %w", rx.TXAnt, err)
			}
		}
		b.radio.SetSlice(sl.Index, "dax=0") // never share a DAX channel with a receiver
		// Band persistence can restore an old slice instead of using the
		// create arguments, so set mode and frequency and wait for both.
		for _, set := range []func(flex.ReplyFunc){
			func(cb flex.ReplyFunc) { b.radio.SetMode(sl.Index, rx.Mode, cb) },
			func(cb flex.ReplyFunc) { b.radio.Tune(sl.Index, freq, cb) },
		} {
			if _, err := radioDo(set); err != nil {
				b.radio.RemoveSlice(sl.Index)
				return fmt.Errorf("cannot set up the TX slice: %w", err)
			}
		}
		tx, ours = sl, true
	}
	ch.mu.Lock()
	ch.split.on, ch.split.idx, ch.split.ours = true, tx.Index, ours
	ch.split.letter, ch.split.handle = tx.Letter, tx.ClientHandle
	ch.mu.Unlock()
	if b.splitBy == nil {
		b.splitBy = map[int]*Channel{}
	}
	b.splitBy[tx.Index] = ch
	if !b.onAir() { // otherwise the TX flag moves when this channel keys
		b.radio.SetSlice(tx.Index, "tx=1")
	}
	if !ours && wanted != 0 && tx.FreqHz != wanted {
		b.radio.Tune(tx.Index, wanted, nil)
	}
	ch.lg.Info("split on: receive Slice %s, transmit Slice %s", rx.Letter, tx.Letter)
	return nil
}

// endSplit turns split off, hands TX back to the channel's slice and removes
// the slice if we created it.
func (b *Bridge) endSplit(ch *Channel, reason string) {
	b.splitMu.Lock()
	defer b.splitMu.Unlock()
	ch.mu.Lock()
	sp := ch.split
	ch.split = splitState{}
	ch.mu.Unlock()
	if !sp.on {
		return
	}
	if sp.xit {
		b.endXITSplit(ch, sp)
		ch.lg.Info("split off: %s", reason)
		return
	}
	free := b.waitOffAir()
	snap := b.radio.Snapshot()
	if snap.Connected {
		busy := !free
		if rx, ok := snap.SliceByLetter(ch.cfg.Slice); ok && !busy {
			b.radio.SetSlice(rx.Index, "tx=1")
		}
		if sl, ok := sp.find(&snap); ok && sp.ours {
			if sl.TX && b.radio.Transmitting() {
				ch.lg.Warn("Slice %s is transmitting, so it was left open", sl.Letter)
			} else {
				b.radio.RemoveSlice(sp.idx)
			}
		}
	}
	ch.lg.Info("split off: %s", reason)
}

func (b *Bridge) endAllSplits(reason string) {
	for _, ch := range b.channelList() {
		b.endSplit(ch, reason)
	}
}

// lost reports why the split no longer exists on the radio, or "".
func (sp splitState) lost(s *flex.Snapshot) string {
	sl, ok := sp.find(s)
	switch {
	case !ok:
		return "the TX slice is gone"
	case sp.xit && !sl.XITOn:
		return "XIT was turned off"
	}
	return ""
}

// dropLostSplit forgets a split whose TX slice or XIT is gone.
func (ch *Channel) dropLostSplit(s *flex.Snapshot) {
	sp := ch.splitInfo()
	if !sp.on {
		return
	}
	why := "the radio connection was lost"
	if s.Connected {
		if _, ok := s.SliceByLetter(ch.cfg.Slice); !ok {
			return // the whole station is reshuffling; decide later
		}
		if sp.lost(s) == "" {
			return
		}
		// s may be older than the split itself.
		fresh := ch.b.radio.Snapshot()
		if why = sp.lost(&fresh); why == "" {
			return
		}
	} else if sp.xit {
		why += "; check whether XIT is still on"
	}
	ch.mu.Lock()
	if ch.split != sp {
		ch.mu.Unlock()
		return
	}
	ch.split = splitState{}
	ch.mu.Unlock()
	ch.lg.Warn("split off: %s", why)
}
