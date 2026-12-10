package bridge

import (
	"fmt"
	"time"

	"github.com/va3mw/SliceTCI/internal/flex"
	"github.com/va3mw/SliceTCI/internal/tci"
)

// Split by XIT: the receive slice also transmits, offset by XIT. VFO B is the
// slice frequency plus the offset. A client setting either VFO keeps VFO B
// where it asked; tuning on the radio keeps the offset, as XIT does.

// maxXIT is the radio's XIT range, in Hz either side.
const maxXIT = 99_999

// xitUnkeyWait is how long ending split waits for the radio to stop
// transmitting before leaving the rest to the background.
const xitUnkeyWait = 2 * time.Second

func inXITRange(offset int64) bool { return offset >= -maxXIT && offset <= maxXIT }

func xitCmd(idx int, on bool, offset int) string {
	return fmt.Sprintf("slice set %d xit_freq=%d xit_on=%s", idx, offset, flex.OnOff(on))
}

// enableXITSplit is called with splitMu held.
func (b *Bridge) enableXITSplit(ch *Channel, rx flex.Slice, wanted int64) error {
	prevOn, prevFreq := rx.XITOn, rx.XITFreq
	// If the last split's XIT was never undone, what is set now is ours.
	if r := ch.xitRestore; r != nil && r.letter == rx.Letter {
		prevOn, prevFreq = r.prevOn, r.prevFreq
	}
	var offset int64
	switch {
	case wanted != 0:
		offset = wanted - rx.FreqHz
	case prevOn:
		offset = int64(prevFreq)
	}
	if !inXITRange(offset) {
		return fmt.Errorf("%d Hz is more than XIT can reach; set Split uses to Second slice", wanted)
	}
	if _, err := radioDo(func(cb flex.ReplyFunc) {
		b.radio.Command(xitCmd(rx.Index, true, int(offset)), cb)
	}); err != nil {
		return fmt.Errorf("cannot set XIT: %w", err)
	}
	for deadline := time.Now().Add(sliceWait); ; time.Sleep(20 * time.Millisecond) {
		snap := b.radio.Snapshot()
		if sl, ok := sliceByIndex(&snap, rx.Index); ok && sl.XITOn && sl.XITFreq == int(offset) {
			break
		}
		if time.Now().After(deadline) {
			b.radio.Command(xitCmd(rx.Index, prevOn, prevFreq), nil)
			return fmt.Errorf("the radio did not report XIT")
		}
	}
	ch.xitRestore = nil
	ch.mu.Lock()
	ch.split = splitState{
		on: true, xit: true, idx: rx.Index, letter: rx.Letter, handle: rx.ClientHandle,
		wanted: ch.split.wanted, prevOn: prevOn, prevFreq: prevFreq,
	}
	ch.mu.Unlock()
	if !rx.TX && !b.onAir() {
		b.radio.SetSlice(rx.Index, "tx=1")
	}
	ch.lg.Info("split on: Slice %s, XIT %+d Hz", rx.Letter, offset)
	return nil
}

// endXITSplit puts XIT back as it was. Changing it during a transmission
// would move the signal, so it waits for the radio to unkey. Called with
// splitMu held.
func (b *Bridge) endXITSplit(ch *Channel, sp splitState) {
	r := &sp
	ch.xitRestore = r
	for deadline := time.Now().Add(xitUnkeyWait); b.radio.Transmitting(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			ch.lg.Warn("the radio is transmitting; XIT will be put back when it stops")
			go func() {
				for b.radio.Transmitting() {
					select {
					case <-b.quit:
						return
					case <-time.After(100 * time.Millisecond):
					}
				}
				b.splitMu.Lock()
				defer b.splitMu.Unlock()
				if ch.xitRestore == r {
					b.flushXIT(ch)
				}
			}()
			return
		}
	}
	b.flushXIT(ch)
}

// flushXIT undoes a split offset that is still set. Called with splitMu held.
func (b *Bridge) flushXIT(ch *Channel) {
	r := ch.xitRestore
	if r == nil {
		return
	}
	ch.xitRestore = nil
	snap := b.radio.Snapshot()
	if _, ok := r.find(&snap); !ok {
		ch.lg.Warn("Slice %s is no longer there; check its XIT", r.letter)
		return
	}
	b.radio.Command(xitCmd(r.idx, r.prevOn, r.prevFreq), nil)
}

func (ch *Channel) setPending(hz int64) {
	ch.mu.Lock()
	ch.split.pending = hz
	ch.mu.Unlock()
}

// xitSetTX handles a client setting VFO B during an XIT split. A frequency
// out of reach blocks transmit until a VFO change brings it into range, so
// the client never transmits somewhere it did not ask for.
func (b *Bridge) xitSetTX(c *client, hz int64) {
	ch := c.ch
	sp := ch.splitInfo()
	cur := ch.currentView()
	offset := hz - cur.Freq
	if !inXITRange(offset) {
		ch.setPending(hz)
		ch.lg.Warn("#%d TX frequency %d Hz is beyond XIT range; transmit is blocked until it is back in range", c.id, hz)
		c.sendText(tci.Fmt("vfo", 0, 1, cur.vfoB()))
		return
	}
	ch.setPending(0)
	b.radio.Command(fmt.Sprintf("slice set %d xit_freq=%d", sp.idx, offset), b.resyncOnError(ch))
	ch.pinAndBroadcast(c, "txfreq", hz, tci.Fmt("vfo", 0, 1, hz))
}

// xitFollow adjusts the offset when a client moves VFO A to hz, so that
// VFO B stays put. Out of reach (a band change), VFO B follows VFO A.
func (b *Bridge) xitFollow(c *client, hz int64) {
	ch := c.ch
	sp := ch.splitInfo()
	target := sp.pending
	if target == 0 {
		target = ch.currentView().TXFreq
	}
	offset := target - hz
	if !inXITRange(offset) {
		if sp.pending != 0 {
			return // still out of reach
		}
		offset, target = 0, hz
	}
	ch.setPending(0)
	b.radio.Command(fmt.Sprintf("slice set %d xit_freq=%d", sp.idx, offset), b.resyncOnError(ch))
	ch.pinAndBroadcast(c, "txfreq", target, tci.Fmt("vfo", 0, 1, target))
}
