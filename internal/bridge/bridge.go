// Package bridge connects TCI channels to the radio's slices and DAX streams,
// and owns transmit arbitration and the safety unkey.
package bridge

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/va3mw/SliceTCI/internal/audio"
	"github.com/va3mw/SliceTCI/internal/config"
	"github.com/va3mw/SliceTCI/internal/flex"
	"github.com/va3mw/SliceTCI/internal/logx"
	"github.com/va3mw/SliceTCI/internal/tci"
)

type stopper interface{ Stop() }

// txOwner is the single TCI client currently keying the transmitter.
//
// Lock order: Bridge.mu, then client.mu. Channel.mu is never held while
// calling into the Bridge, and the Bridge never calls a Channel while
// holding Bridge.mu.
type txOwner struct {
	c           *client
	tciAudio    bool
	tune        bool
	since       time.Time
	lastAudio   time.Time
	lastChrono  time.Time
	outstanding int // 48 kHz frames requested by TX_CHRONO and not yet received
	restoreDAX  bool
	txIdx       int   // radio slice being transmitted on
	cw          *cwTx // non-nil while CW macros are being sent
	chronos     int   // TX_CHRONO requests sent this session
	blocks      int   // TX audio blocks received this session

	// TX audio health, reported when the transmission ends.
	chronoSent    []time.Time   // send times of unanswered TX_CHRONO requests, oldest first
	replyMax      time.Duration // slowest client answer to a TX_CHRONO
	replyEst      time.Duration // recent answer time: jumps up, decays slowly; sets how far ahead to ask
	replySum      time.Duration
	replies       int
	underruns     int  // times the FIFO ran dry after audio had started
	silentFrames  int  // 48 kHz frames of silence those underruns sent
	inUnderrun    bool // the last pull was short
	minFifoFrames int  // lowest FIFO level after audio started; -1 until then
}

type Bridge struct {
	log   *logx.Logger
	lg    *logx.Source
	cfg   *config.Store
	radio *flex.Radio
	disc  *flex.Discovery
	onUI  func()

	chMu     sync.Mutex
	channels [config.MaxChannels]*Channel

	mu     sync.Mutex
	tx     *txOwner
	render stopper
	fifo   *audio.Fifo

	// newRender starts sending TX audio to the radio; replaced in tests.
	newRender func(pull func([]float32)) stopper
	dtx       *directTX
	txPeak    atomic.Uint32 // float32 bits, TX audio peak since last status
	dtxEpoch  atomic.Uint64 // radio session the dax_tx stream was prepared for

	spotMu sync.Mutex
	spots  map[string]*spot // by callsign; see spots.go

	splitMu  sync.Mutex       // serialises slice creation and removal
	splitBy  map[int]*Channel // TX slice index -> channel, guarded by splitMu
	ownEpoch atomic.Uint64    // radio session whose own slices were opened

	cwMu     sync.Mutex  // orders "cwx send" against "cwx clear"
	ownDrive atomic.Bool // a client has set the power on our own station

	uiDirty atomic.Bool
	quit    chan struct{}
}

func New(l *logx.Logger, cfg *config.Store, onUI func()) *Bridge {
	b := &Bridge{log: l, lg: l.Src("bridge"), cfg: cfg, onUI: onUI, quit: make(chan struct{})}
	b.fifo = audio.NewFifo(audio.Rate) // up to 1 s of TX audio
	b.radio = flex.NewRadio(l, b.onRadioUpdate)
	b.radio.OnSpot = b.onSpotEvent
	b.radio.OnCWSent = b.onCWSent
	b.radio.SetOwnStation(func() (on bool, id string) {
		cfg.Read(func(c *config.Config) { on, id = c.OwnStation, c.OwnClientID })
		return
	}, func(id string) {
		b.saveConfig(func(c *config.Config) { c.OwnClientID = id })
	})
	b.dtx = newDirectTX(b.radio, l.Src("dax-tx"))
	b.dtx.int16Mode = func() (on bool) {
		cfg.Read(func(c *config.Config) { on = !c.TXFloat })
		return on
	}
	b.newRender = b.dtx.start
	b.disc = flex.NewDiscovery(l, b.notifyUI)
	return b
}

func (b *Bridge) Start() {
	b.disc.Start()
	b.ApplyChannels()
	go b.txLoop()
	go b.sensorLoop()
	go b.uiLoop()
	c := b.cfg.Get()
	if c.AutoConnect && (c.RadioSerial != "" || c.RadioIP != "") {
		go func() {
			// Give discovery a moment so we can match the radio by serial.
			for i := 0; i < 20 && c.RadioSerial != ""; i++ {
				if _, ok := b.disc.Find(c.RadioSerial); ok {
					break
				}
				time.Sleep(250 * time.Millisecond)
			}
			b.Connect(c.RadioSerial, c.RadioIP)
		}()
	}
}

func (b *Bridge) Shutdown() {
	close(b.quit)
	b.releaseAll("shutting down")
	b.endAllSplits("shutting down")
	b.chMu.Lock()
	for i, ch := range b.channels {
		if ch != nil {
			ch.stop()
			b.channels[i] = nil
		}
	}
	b.chMu.Unlock()
	b.radio.Disconnect()
	b.disc.Stop()
}

// Connect to a radio by discovery serial, or by IP when serial is "".
func (b *Bridge) Connect(serial, ip string) error {
	model := ""
	if serial != "" {
		r, ok := b.disc.Find(serial)
		if !ok {
			if ip == "" {
				return fmt.Errorf("radio %s not found on the network", serial)
			}
			b.lg.Warn("radio %s not seen in discovery; trying last IP %s", serial, ip)
		} else {
			ip, model = r.IP, r.Model
		}
	}
	if ip == "" {
		return errors.New("no radio selected")
	}
	b.saveConfig(func(c *config.Config) { c.RadioSerial, c.RadioIP, c.AutoConnect = serial, ip, true })
	b.radio.Connect(ip, model, b.cfg.Get().Station)
	b.notifyUI()
	return nil
}

// saveConfig applies f to the settings and logs a failed save. The change
// takes effect either way.
func (b *Bridge) saveConfig(f func(c *config.Config)) {
	if err := b.cfg.Update(f); err != nil {
		b.lg.Error("%v", err)
	}
}

func (b *Bridge) Disconnect() {
	b.releaseAll("radio disconnect requested")
	b.endAllSplits("radio disconnect requested")
	b.saveConfig(func(c *config.Config) { c.AutoConnect = false })
	b.radio.Disconnect()
	b.notifyUI()
}

func (b *Bridge) SelectStation(name string) {
	b.releaseAll("station changed")
	b.endAllSplits("station changed")
	b.saveConfig(func(c *config.Config) { c.Station = name })
	b.radio.SetStation(name)
}

// ApplyChannels starts, stops or restarts listeners to match the config.
// Channels whose settings did not change keep their clients.
func (b *Bridge) ApplyChannels() {
	c := b.cfg.Get()
	b.chMu.Lock()
	var started []*Channel
	for i := 0; i < config.MaxChannels; i++ {
		want := i < c.ChannelCount
		cur := b.channels[i]
		if cur != nil && want && cur.cfg.SameExceptGain(c.Channels[i]) {
			cur.setRXGain(c.Channels[i].RXGain()) // gain changes don't drop clients
			continue
		}
		if cur != nil {
			cur.stop()
			b.channels[i] = nil
			cur = nil
		}
		if want && cur == nil {
			ch := newChannel(b, i, c.Channels[i])
			ch.start()
			b.channels[i] = ch
			started = append(started, ch)
		}
	}
	b.chMu.Unlock()
	snap := b.radio.Snapshot()
	for _, ch := range started {
		ch.sync(&snap)
	}
	if snap.OwnStation {
		go b.ensureOwnSlices()
	}
	b.notifyUI()
}

// PreviewRXGain applies an RX gain to channel i at once without saving it,
// so the Edit dialog's slider is heard live. OK saves the value; Cancel
// previews the saved one again.
func (b *Bridge) PreviewRXGain(i, db int) {
	b.chMu.Lock()
	var ch *Channel
	if i >= 0 && i < len(b.channels) {
		ch = b.channels[i]
	}
	b.chMu.Unlock()
	if ch != nil {
		ch.setRXGain(db)
	}
}

func (b *Bridge) channelList() []*Channel {
	b.chMu.Lock()
	defer b.chMu.Unlock()
	var out []*Channel
	for _, ch := range b.channels {
		if ch != nil {
			out = append(out, ch)
		}
	}
	return out
}

func (b *Bridge) onRadioUpdate() {
	snap := b.radio.Snapshot()
	// Create the dax_tx stream once per session, as soon as we are bound, so
	// the first key does not wait for the radio.
	if snap.Connected && snap.BoundHandle != 0 {
		if e := b.radio.Epoch(); b.dtxEpoch.Swap(e) != e {
			go b.dtx.prepare()
		}
	}
	if snap.Connected && snap.OwnStation {
		if e := b.radio.Epoch(); b.ownEpoch.Swap(e) != e {
			time.AfterFunc(ownSliceDelay, b.ensureOwnSlices)
		}
	}
	for _, ch := range b.channelList() {
		ch.sync(&snap)
	}
	b.mu.Lock()
	o := b.tx
	b.mu.Unlock()
	if o != nil {
		if !snap.Connected {
			b.releaseTX(o.c, "radio connection lost")
		} else if _, ok := snap.SliceByLetter(o.c.ch.cfg.Slice); !ok {
			b.releaseTX(o.c, "transmitting slice was closed")
		} else if _, ok := sliceByIndex(&snap, o.txIdx); !ok {
			b.releaseTX(o.c, "transmitting slice was closed")
		}
	}
	b.notifyUI()
}

// resyncOnError returns a reply callback that restores the real state on failure.
func (b *Bridge) resyncOnError(ch *Channel) flex.ReplyFunc {
	return func(code uint32, _ string) {
		if code != 0 {
			ch.resync()
		}
	}
}

// ---- transmit ----

// digitalFor returns the data mode matching a voice sideband mode, or "" if
// the mode should be left alone (already digital, CW, AM, FM, ...).
func digitalFor(mode string) string {
	switch strings.ToUpper(mode) {
	case "USB":
		return "DIGU"
	case "LSB":
		return "DIGL"
	}
	return ""
}

func isDigital(mode string) bool {
	m := strings.ToUpper(mode)
	return m == "DIGU" || m == "DIGL" || m == "RTTY"
}

func (b *Bridge) isTXOwner(c *client) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tx != nil && b.tx.c == c
}

// canTransmit checks the radio would allow a transmission on this channel
// and returns the slice it would use.
func (b *Bridge) canTransmit(ch *Channel, snap *flex.Snapshot) (flex.Slice, error) {
	var none flex.Slice
	if !snap.Connected {
		return none, errors.New("radio not connected")
	}
	sl, ok := ch.txSlice(snap)
	if !ok {
		return none, fmt.Errorf("slice %s is not open", ch.cfg.Slice)
	}
	if snap.TX.Inhibit {
		return none, errors.New("transmit is inhibited on the radio")
	}
	if !snap.Interlock.TxAllowed {
		return none, fmt.Errorf("radio reports transmit not allowed (%s)", snap.Interlock.Reason)
	}
	return sl, nil
}

// keyedOn reports whether a client of this channel holds the transmitter.
func (b *Bridge) keyedOn(ch *Channel) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tx != nil && b.tx.c.ch == ch
}

// requestTX keys the transmitter for client c on its channel's TX slice.
func (b *Bridge) requestTX(c *client, tciAudio, tune bool) error {
	b.splitMu.Lock() // split must not change while we set up the transmission
	defer b.splitMu.Unlock()
	snap := b.radio.Snapshot()
	sl, err := b.canTransmit(c.ch, &snap)
	if err != nil {
		return err
	}
	b.mu.Lock()
	busyCW := b.tx != nil && b.tx.c == c && b.tx.cw != nil
	other := b.tx != nil && b.tx.c != c
	b.mu.Unlock()
	if busyCW {
		return errors.New("CW is being sent")
	}
	if !other {
		if err := b.prepareOwnTX(&snap, sl); err != nil {
			return err
		}
	}
	b.mu.Lock()
	if b.tx != nil && b.tx.c != c {
		other := b.tx.c
		b.mu.Unlock()
		return fmt.Errorf("client #%d on Slice %s is already transmitting", other.id, other.ch.cfg.Slice)
	}
	now := time.Now()
	o := b.tx
	if o == nil {
		o = &txOwner{c: c, since: now, minFifoFrames: -1}
		b.tx = o
	}
	o.tciAudio, o.tune, o.txIdx = tciAudio, tune, sl.Index
	o.lastAudio, o.outstanding = now, 0
	var setDAX, tempDAX, openRender bool
	var digitalMode string
	if tciAudio {
		if b.render == nil {
			b.fifo.Reset()
			openRender = true
		}
		if b.cfg.Get().DigitalOnTX {
			// The client is sending its own audio, so this is a data
			// transmission: make sure the radio is set up for it, and
			// leave it that way so the operator can see what changed.
			digitalMode = digitalFor(sl.Mode)
			setDAX = !snap.TX.DAX
		} else if !isDigital(sl.Mode) && !snap.TX.DAX && !o.restoreDAX {
			o.restoreDAX, setDAX, tempDAX = true, true, true // undone on unkey
		}
	}
	b.mu.Unlock()

	// Start the TX audio sender outside the lock: nothing may wait on b.mu
	// while it is created.
	if openRender {
		r := b.newRender(b.pullTX)
		b.mu.Lock()
		if b.tx == o && b.render == nil {
			b.render, r = r, nil
		}
		b.mu.Unlock()
		if r != nil { // released (or replaced) while opening
			r.Stop()
		}
	}

	if !sl.TX {
		b.lg.Info("making Slice %s the TX slice", sl.Letter)
		b.radio.SetSlice(sl.Index, "tx=1")
	}
	if digitalMode != "" {
		b.lg.Warn("Slice %s was in %s while client #%d transmits TCI audio: switching it to %s", sl.Letter, sl.Mode, c.id, digitalMode)
		b.radio.SetMode(sl.Index, digitalMode, nil)
	}
	if setDAX {
		if tempDAX {
			b.lg.Info("Slice %s is in %s: switching TX audio source to DAX while TCI transmits", sl.Letter, sl.Mode)
		} else {
			b.lg.Warn("TX DAX was off: turning it on so client #%d's TCI audio reaches the transmitter", c.id)
		}
		b.radio.SetTransmit("dax=1")
	}
	src := "radio audio (mic)"
	if tciAudio {
		src = "TCI audio"
	}
	if tune {
		b.lg.Info("client #%d TUNE on Slice %s", c.id, sl.Letter)
		b.radio.TuneTX(true)
	} else {
		b.lg.Info("client #%d keyed Slice %s using %s", c.id, sl.Letter, src)
		b.radio.Xmit(true)
	}
	b.notifyUI()
	return nil
}

// dbToGain converts decibels to a linear amplitude factor.
func dbToGain(db float64) float32 { return float32(math.Pow(10, db/20)) }

// pullTX feeds the TX audio sink: FIFO audio with the TX gain applied, and
// the peak recorded for the TX meter.
func (b *Bridge) pullTX(out []float32) {
	got := b.fifo.Read(out)
	b.noteFifo(len(out)/2-got, b.fifo.Frames())
	var db int
	b.cfg.Read(func(c *config.Config) { db = c.TXGainDB })
	g := dbToGain(float64(db))
	var peak float32
	for i, v := range out {
		v *= g
		out[i] = v
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	for {
		old := b.txPeak.Load()
		if peak <= math.Float32frombits(old) || b.txPeak.CompareAndSwap(old, math.Float32bits(peak)) {
			return
		}
	}
}

// noteFifo records TX audio health after a pull that came up short frames
// short, leaving left frames in the FIFO. Before the client's first audio
// block a short pull is expected and not counted.
func (b *Bridge) noteFifo(short, left int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o := b.tx
	if o == nil || !o.tciAudio || o.blocks == 0 {
		return
	}
	if o.minFifoFrames < 0 || left < o.minFifoFrames {
		o.minFifoFrames = left
	}
	if short <= 0 {
		o.inUnderrun = false
		return
	}
	if !o.inUnderrun {
		o.underruns++
		o.inUnderrun = true
	}
	o.silentFrames += short
}

// txHealth summarises TX audio health for the unkey log line.
func (o *txOwner) txHealth() string {
	ms := func(frames int) int { return frames * 1000 / audio.Rate }
	s := fmt.Sprintf(", %d TX_CHRONO sent, %d audio blocks received", o.chronos, o.blocks)
	if o.replies > 0 {
		s += fmt.Sprintf(", client answers avg %d ms max %d ms", (o.replySum / time.Duration(o.replies)).Milliseconds(), o.replyMax.Milliseconds())
	}
	if o.minFifoFrames >= 0 {
		s += fmt.Sprintf(", min buffer %d ms", ms(o.minFifoFrames))
	}
	if o.underruns > 0 {
		s += fmt.Sprintf(", %d underruns (%d ms of silence sent)", o.underruns, ms(o.silentFrames))
	} else {
		s += ", no underruns"
	}
	return s
}

// releaseTX unkeys if c is the current owner.
func (b *Bridge) releaseTX(c *client, reason string) {
	b.mu.Lock()
	o := b.tx
	if o == nil || o.c != c {
		b.mu.Unlock()
		return
	}
	b.endTX(o, reason)
}

// endTX ends o's transmission. It is called with b.mu held and unlocks it.
func (b *Bridge) endTX(o *txOwner, reason string) {
	c := o.c
	b.tx = nil
	r := b.render
	b.render = nil
	b.mu.Unlock()

	switch {
	case o.cw != nil:
		if reason != "CW sent" { // cut short: empty the keyer and unkey
			b.cwMu.Lock()
			b.radio.ClearCW()
			b.radio.Xmit(false)
			b.cwMu.Unlock()
		}
	case o.tune:
		b.radio.TuneTX(false)
	default:
		b.radio.Xmit(false)
	}
	if o.restoreDAX {
		b.radio.SetTransmit("dax=0")
	}
	if r != nil {
		go r.Stop()
	}
	stats := ""
	if o.tciAudio {
		b.mu.Lock() // pullTX may still be updating o
		stats = o.txHealth()
		b.mu.Unlock()
	}
	b.lg.Info("unkeyed Slice %s (client #%d): %s, keyed %.1f s%s", c.ch.cfg.Slice, c.id, reason, time.Since(o.since).Seconds(), stats)
	c.ch.pinAndBroadcast(nil, "trx", false)
	c.ch.pinAndBroadcast(nil, "tune", false)
	b.notifyUI()
}

// unkeyRequest handles TRX/TUNE false from any client. Any TCI client may
// unkey TCI transmit; transmit started elsewhere (SmartSDR MOX) is left alone.
func (b *Bridge) unkeyRequest(c *client, reason string) {
	b.mu.Lock()
	o := b.tx
	b.mu.Unlock()
	if o == nil {
		return
	}
	if o.c != c {
		reason = fmt.Sprintf("unkeyed by client #%d", c.id)
	}
	b.releaseTX(o.c, reason)
}

func (b *Bridge) releaseAll(reason string) {
	b.mu.Lock()
	o := b.tx
	b.mu.Unlock()
	if o != nil {
		b.releaseTX(o.c, reason)
	}
}

// txAudio accepts a TX_AUDIO_STREAM frame from a client.
func (b *Bridge) txAudio(c *client, h tci.Header, s []float32) {
	b.mu.Lock()
	o := b.tx
	ok := o != nil && o.c == c && o.tciAudio
	b.mu.Unlock()
	if !ok {
		return
	}
	st := c.toStereo48k(h, s)
	b.fifo.Write(st)
	b.mu.Lock()
	if b.tx == o {
		o.blocks++
		o.lastAudio = time.Now()
		if len(o.chronoSent) > 0 {
			d := o.lastAudio.Sub(o.chronoSent[0])
			o.chronoSent = o.chronoSent[1:]
			o.replies++
			o.replySum += d
			if d > o.replyMax {
				o.replyMax = d
			}
			o.replyEst = max(d, o.replyEst*99/100)
		}
		o.outstanding -= len(st) / 2
		if o.outstanding < 0 {
			o.outstanding = 0
		}
	}
	b.mu.Unlock()
}

// maxReplyAllowance caps how much client answer time the TX_CHRONO pacing
// covers, so one stalled answer cannot queue seconds of audio.
const maxReplyAllowance = 250 * time.Millisecond

// txLoop paces TX_CHRONO requests from the TX FIFO level and enforces the
// safety unkey when a transmitting client stops sending audio.
func (b *Bridge) txLoop() {
	t := time.NewTicker(5 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-b.quit:
			return
		case <-t.C:
		}
		var timeout, maxTX time.Duration
		var maxTXSeconds int
		b.cfg.Read(func(c *config.Config) {
			timeout = time.Duration(c.UnkeyTimeoutMs) * time.Millisecond
			maxTX = time.Duration(c.MaxTXSeconds) * time.Second
			maxTXSeconds = c.MaxTXSeconds
		})
		b.mu.Lock()
		o := b.tx
		if o == nil {
			b.mu.Unlock()
			continue
		}
		// TX watchdog: applies to every kind of TCI keying (TCI audio,
		// radio audio, TUNE), however healthy the client looks.
		if keyed := time.Since(o.since); keyed > maxTX {
			b.mu.Unlock()
			b.lg.Warn("SAFETY: client #%d has transmitted for %s, over the %d s limit", o.c.id, keyed.Round(time.Second), maxTXSeconds)
			b.releaseTX(o.c, "TX time limit reached (watchdog)")
			continue
		}
		if o.cw != nil {
			// Decide and release in one step, so text queued meanwhile is
			// never left sending without an owner.
			if why := b.cwFinished(o.cw); why != "" {
				b.endTX(o, why)
			} else {
				b.mu.Unlock()
			}
			continue
		}
		if !o.tciAudio {
			b.mu.Unlock()
			continue
		}
		if silent := time.Since(o.lastAudio); silent > timeout {
			// If the FIFO is still full the client was fine; the DAX TX
			// stream to the radio is not taking audio.
			stalled := o.blocks > 0 && b.fifo.Frames() >= o.c.txBufferMs()*audio.Rate/1000
			b.mu.Unlock()
			if stalled {
				b.lg.Error("SAFETY: TX audio is not being sent to the radio (DAX TX stream stalled)")
				b.releaseTX(o.c, "DAX TX stream stalled (safety unkey)")
			} else {
				b.lg.Warn("SAFETY: no TX audio from client #%d for %d ms", o.c.id, silent.Milliseconds())
				b.releaseTX(o.c, "TX audio stopped (safety unkey)")
			}
			continue
		}
		// Forget requests the client never answered so we ask again.
		if o.outstanding > 0 && time.Since(o.lastChrono) > 250*time.Millisecond && time.Since(o.lastAudio) > 250*time.Millisecond {
			o.outstanding = 0
			o.chronoSent = nil
		}
		c := o.c
		level := b.fifo.Frames() + o.outstanding
		// The oldest unanswered request's wait is a lower bound on the
		// answer time, which covers the start before any answer arrives.
		ahead := o.replyEst
		if len(o.chronoSent) > 0 {
			ahead = max(ahead, time.Since(o.chronoSent[0]))
		}
		ahead = min(ahead, maxReplyAllowance)
		b.mu.Unlock()

		// Keep the client's buffering target of audio actually queued.
		// Requested audio counts towards the level, so also keep enough on
		// order to cover the client's answer time; otherwise a client that
		// answers slower than the target starves the radio.
		target := c.txBufferMs()*audio.Rate/1000 + int(ahead.Seconds()*audio.Rate)
		if level >= target {
			continue
		}
		frame, f48 := c.chronoFrame()
		if !c.sendAudio(frame) {
			continue
		}
		b.mu.Lock()
		if b.tx == o {
			o.chronos++
			o.outstanding += f48
			o.lastChrono = time.Now()
			o.chronoSent = append(o.chronoSent, o.lastChrono)
		}
		b.mu.Unlock()
	}
}

// ---- UI ----

func (b *Bridge) notifyUI() { b.uiDirty.Store(true) }

func (b *Bridge) uiLoop() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	n := 0
	for {
		select {
		case <-b.quit:
			return
		case <-t.C:
		}
		n++
		// Push on change, and at least every second for level meters.
		if b.uiDirty.Swap(false) || n%4 == 0 {
			if b.onUI != nil {
				b.onUI()
			}
		}
	}
}

type Status struct {
	Radio    flex.Snapshot    `json:"radio"`
	Radios   []flex.RadioInfo `json:"radios"`
	Channels []ChannelStatus  `json:"channels"`
	TXOwner  string           `json:"tx_owner"`
	TXLevel  float32          `json:"tx_level"` // peak TX audio since the last status
	Config   config.Config    `json:"config"`
	// SliceLimit is how many channels the connected (or last) radio can
	// serve: its slice count, at most config.MaxChannels.
	SliceLimit int `json:"slice_limit"`
}

// SliceLimit is the most channels worth adding: the radio's slice count from
// discovery, else from its model name, else config.MaxChannels.
func (b *Bridge) SliceLimit() int {
	n := 0
	if r, ok := b.disc.Find(b.cfg.Get().RadioSerial); ok {
		n = r.MaxSlices
		if n == 0 {
			n = flex.ModelMaxSlices(r.Model)
		}
	}
	if n == 0 {
		n = flex.ModelMaxSlices(b.radio.Snapshot().Model)
	}
	if n <= 0 || n > config.MaxChannels {
		n = config.MaxChannels
	}
	return n
}

// Status reports the bridge state for the UI. Level meters report the peak
// since the last reset; resetMeters starts a new measuring period, and only
// the periodic push should set it.
func (b *Bridge) Status(resetMeters bool) Status {
	st := Status{Radio: b.radio.Snapshot(), Radios: b.disc.List(), Config: b.cfg.Get(), SliceLimit: b.SliceLimit()}
	if resetMeters {
		st.TXLevel = math.Float32frombits(b.txPeak.Swap(0))
	} else {
		st.TXLevel = math.Float32frombits(b.txPeak.Load())
	}
	for _, ch := range b.channelList() {
		st.Channels = append(st.Channels, ch.status(resetMeters))
	}
	b.mu.Lock()
	if b.tx != nil {
		kind := "TX"
		if b.tx.tune {
			kind = "TUNE"
		}
		if b.tx.cw != nil {
			kind = "CW"
		}
		st.TXOwner = fmt.Sprintf("%s: Slice %s, client #%d", kind, b.tx.c.ch.cfg.Slice, b.tx.c.id)
	}
	b.mu.Unlock()
	return st
}
