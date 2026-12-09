package bridge

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/va3mw/SliceTCI/internal/tci"
)

// CW macros are played by the radio's CWX keyer. While text is queued the
// sending client owns the transmitter, so the usual rules apply: one client
// at a time, unkey on disconnect, and the TX watchdog.

const (
	minWPM, maxWPM = 5, 60
	defaultWPM     = 20
	maxCWChars     = 500
	// cwIdle is how long the radio must be back in receive, after the last
	// character, before the client gives up the transmitter.
	cwIdle = 500 * time.Millisecond
)

// cwTx is the CW part of a txOwner, guarded by Bridge.mu.
type cwTx struct {
	pending  int // sends the radio has not answered yet
	last     int // CWX buffer index of the last queued character
	callEnd  int // index of the last character of a CW_MSG callsign
	call     string
	deadline time.Time // give up even if the radio never reports progress
	empty    bool      // the last character has been reached
	idleFrom time.Time
}

// cwText turns TCI macro text into what a CWX command can carry. Anything
// else is dropped, which also keeps quotes and line breaks out of the radio
// command. dropped reports speed markers or characters that were removed.
func cwText(s string) (text string, dropped bool) {
	s = strings.NewReplacer("^", ":", "~", ",", "*", ";").Replace(s)
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune(" .,?/=+-:;()'@", r):
			if b.Len() < maxCWChars {
				b.WriteRune(r)
				continue
			}
			dropped = true
		case r == '|': // prosign brackets: the letters are sent normally
			dropped = true
		default:
			dropped = true
		}
	}
	return b.String(), dropped
}

// cwMessage joins the parts of CW_MSG. "_" is an empty prefix and "call$2"
// repeats the callsign. callEnd is the offset of the callsign's last
// character.
func cwMessage(prefix, call, suffix string) (text, sentCall string, callEnd int) {
	n := 1
	if c, count, ok := strings.Cut(call, "$"); ok {
		call = c
		if v, err := strconv.Atoi(count); err == nil && v >= 1 && v <= 5 {
			n = v
		}
	}
	call, _ = cwText(strings.TrimSpace(call))
	if prefix != "_" {
		text, _ = cwText(strings.TrimSpace(prefix))
	}
	for i := 0; i < n && call != ""; i++ {
		if text != "" {
			text += " "
		}
		text += call
	}
	callEnd = len(text) - 1
	if s, _ := cwText(strings.TrimSpace(suffix)); s != "" {
		text += " " + s
	}
	return text, call, callEnd
}

// cwDuration is a generous upper bound for sending n characters: 24 dot
// lengths each (the longest common character is 22 with its spacing).
func cwDuration(n, wpm int) time.Duration {
	return time.Duration(n) * 24 * 1200 * time.Millisecond / time.Duration(wpm)
}

func (b *Bridge) cwSpeed() int {
	snap := b.radio.Snapshot()
	if snap.TX.CWSpeed > 0 {
		return snap.TX.CWSpeed
	}
	return defaultWPM
}

func (b *Bridge) setCWSpeed(wpm int) int {
	wpm = min(max(wpm, minWPM), maxWPM)
	b.radio.SetCWSpeed(wpm)
	for _, ch := range b.channelList() {
		ch.broadcast(speedLines(wpm)...)
	}
	return wpm
}

func speedLines(wpm int) []string {
	return []string{tci.Fmt("cw_macros_speed", wpm), tci.Fmt("cw_keyer_speed", wpm)}
}

// sendCW queues text on the radio for client c. call and callEnd are set for
// CW_MSG, so the client can be told when the callsign has gone out.
// replace (CW_MSG) stops what is queued; macros are appended.
func (b *Bridge) sendCW(c *client, text, call string, callEnd int, replace bool) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("nothing to send")
	}
	b.splitMu.Lock()
	defer b.splitMu.Unlock()
	snap := b.radio.Snapshot()
	sl, err := b.canTransmit(c.ch, &snap)
	if err != nil {
		return err
	}
	if tci.FlexToTCI(sl.Mode) != "cw" {
		return fmt.Errorf("slice %s is in %s; switch it to CW first", sl.Letter, sl.Mode)
	}
	wpm := b.cwSpeed()
	b.mu.Lock()
	o := b.tx
	switch {
	case o != nil && o.c != c:
		other := o.c
		b.mu.Unlock()
		return fmt.Errorf("client #%d on Slice %s is already transmitting", other.id, other.ch.cfg.Slice)
	case o != nil && o.cw == nil:
		b.mu.Unlock()
		return errors.New("already transmitting; unkey before sending CW")
	}
	b.mu.Unlock()
	if err := b.prepareOwnTX(&snap, sl); err != nil {
		return err
	}

	b.mu.Lock()
	o = b.tx
	queued := o != nil
	if o == nil {
		o = &txOwner{c: c, txIdx: sl.Index, since: time.Now(), minFifoFrames: -1, cw: &cwTx{callEnd: -1}}
		b.tx = o
	} else if o.c != c || o.cw == nil {
		b.mu.Unlock()
		return errors.New("another transmission started")
	}
	cw := o.cw
	if replace && queued {
		cw.last, cw.call, cw.callEnd, cw.deadline = 0, "", -1, time.Time{}
	}
	cw.pending++
	cw.empty, cw.idleFrom = false, time.Time{}
	if cw.deadline.Before(time.Now()) {
		cw.deadline = time.Now().Add(3 * time.Second)
	}
	cw.deadline = cw.deadline.Add(cwDuration(len(text), wpm))
	b.mu.Unlock()

	if !sl.TX {
		b.radio.SetSlice(sl.Index, "tx=1")
	}
	b.lg.Info("client #%d sends CW on Slice %s: %s", c.id, sl.Letter, text)
	b.cwMu.Lock()
	defer b.cwMu.Unlock()
	b.mu.Lock()
	stillOurs := b.tx == o
	b.mu.Unlock()
	if !stillOurs {
		return errors.New("stopped before the text reached the radio")
	}
	if replace && queued {
		b.radio.ClearCW()
	}
	b.radio.SendCW(text, func(code uint32, msg string) {
		if code != 0 {
			go b.releaseTX(c, "the radio refused the CW text")
			return
		}
		first, _, _ := strings.Cut(msg, ",")
		first, _, _ = strings.Cut(first, "|")
		start, err := strconv.Atoi(strings.TrimSpace(first))
		b.mu.Lock()
		defer b.mu.Unlock()
		cw.pending--
		if err != nil {
			return // no index: the deadline ends the transmission
		}
		cw.last = max(cw.last, start+len(text)-1)
		if call != "" {
			cw.call, cw.callEnd = call, start+callEnd
		}
	})
	b.notifyUI()
	return nil
}

// onCWSent follows the radio's progress through its CWX buffer. It runs on
// the radio reader and must not block.
func (b *Bridge) onCWSent(idx int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o := b.tx
	if o == nil || o.cw == nil {
		return
	}
	cw := o.cw
	if cw.call != "" && cw.callEnd >= 0 && idx >= cw.callEnd {
		o.c.sendText(tci.Fmt("callsign_send", strings.ToLower(cw.call)))
		cw.call = ""
	}
	if !cw.empty && cw.pending == 0 && cw.last > 0 && idx >= cw.last {
		cw.empty = true
		o.c.sendText(tci.Fmt("cw_macros_empty", 0))
	}
}

// cwFinished reports why a CW transmission should end now, or "". Called
// from the TX loop with Bridge.mu held.
func (b *Bridge) cwFinished(cw *cwTx) string {
	now := time.Now()
	if cw.empty {
		if b.radio.Transmitting() {
			cw.idleFrom = time.Time{}
		} else if cw.idleFrom.IsZero() {
			cw.idleFrom = now
		} else if now.Sub(cw.idleFrom) >= cwIdle {
			return "CW sent"
		}
	}
	if now.After(cw.deadline) {
		return "CW should have finished"
	}
	return ""
}

// stopCW stops CW sent over TCI. CWX text queued in SmartSDR is left alone.
func (b *Bridge) stopCW(c *client) {
	b.mu.Lock()
	o := b.tx
	b.mu.Unlock()
	if o != nil && o.cw != nil {
		b.unkeyRequest(c, "client stopped CW")
	}
}

func (c *client) handleCW(cmd tci.Command) {
	ch, b, a := c.ch, c.ch.b, cmd.Args
	var text, call string
	var callEnd int
	switch cmd.Name {
	case "cw_macros":
		if len(a) < 2 {
			return
		}
		var dropped bool
		text, dropped = cwText(strings.Join(a[1:], ","))
		if dropped {
			ch.lg.Info("#%d CW speed markers, prosign brackets and unsupported characters are left out", c.id)
		}
	case "cw_msg":
		if len(a) < 4 {
			ch.lg.Info("#%d correcting a callsign already queued is not supported", c.id)
			return
		}
		text, call, callEnd = cwMessage(a[1], a[2], strings.Join(a[3:], ","))
	}
	if err := b.sendCW(c, text, call, callEnd, cmd.Name == "cw_msg"); err != nil {
		ch.lg.Warn("#%d CW refused: %v", c.id, err)
	}
}
