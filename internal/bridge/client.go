package bridge

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/va3mw/SliceTCI/internal/audio"
	"github.com/va3mw/SliceTCI/internal/flex"
	"github.com/va3mw/SliceTCI/internal/tci"
)

type outMsg struct {
	text string
	bin  []byte
}

// client is one TCI WebSocket connection on a Channel.
type client struct {
	ch     *Channel
	conn   *websocket.Conn
	id     int
	remote string

	out       chan outMsg
	done      chan struct{}
	closeOnce sync.Once
	reason    atomic.Value // string

	audioOn atomic.Bool
	// trx is the transceiver index the client addresses. Every port has
	// one slice, but a client set up as "RX2" talks to index 1; it gets
	// the same slice under that index.
	trx atomic.Int32

	mu         sync.Mutex
	rate       int
	format     uint32
	chans      int
	samples    int
	samplesSet bool
	txBufMs    int
	rxRs       *audio.Resampler
	rxAcc      []float32
	txRs       *audio.Resampler
	txRsKey    int
	dropped    int
	rxSensors  sensorState
	txSensors  sensorState
	ignored    map[string]bool
}

func newClient(ch *Channel, conn *websocket.Conn, id int) *client {
	c := &client{
		ch: ch, conn: conn, id: id, remote: conn.RemoteAddr().String(),
		out: make(chan outMsg, 512), done: make(chan struct{}),
		rate: 48000, format: tci.FmtFloat32, chans: 2, samples: 2048, txBufMs: 50,
		ignored: map[string]bool{},
	}
	c.rxRs = audio.NewResampler(audio.Rate, c.rate, 2)
	return c
}

// run reads from the connection until it closes. The writer runs alongside.
func (c *client) run() {
	go c.writer()
	c.conn.SetReadLimit(1 << 20)
	const readTimeout = 10 * time.Second
	c.conn.SetReadDeadline(time.Now().Add(readTimeout))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(readTimeout))
		return nil
	})
	for {
		mt, data, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				c.close("closed by client")
			} else {
				c.close(err.Error())
			}
			return
		}
		c.conn.SetReadDeadline(time.Now().Add(readTimeout))
		switch mt {
		case websocket.TextMessage:
			c.handleText(string(data))
		case websocket.BinaryMessage:
			c.handleBinary(data)
		}
	}
}

func (c *client) writer() {
	ping := time.NewTicker(2 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-c.done:
			return
		case m := <-c.out:
			c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			var err error
			if m.bin != nil {
				err = c.conn.WriteMessage(websocket.BinaryMessage, m.bin)
			} else {
				err = c.conn.WriteMessage(websocket.TextMessage, []byte(m.text))
			}
			if err != nil {
				c.close("write failed: " + err.Error())
				return
			}
		case <-ping.C:
			if err := c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(2*time.Second)); err != nil {
				c.close("ping failed: " + err.Error())
				return
			}
		}
	}
}

func (c *client) close(reason string) {
	c.closeOnce.Do(func() {
		c.reason.Store(reason)
		close(c.done)
		c.conn.Close()
	})
}

func (c *client) closeReason() string {
	if r, ok := c.reason.Load().(string); ok {
		return r
	}
	return "unknown"
}

// sendText queues text commands, one per WebSocket frame. Lines are built
// for transceiver 0 and rewritten to the index this client uses.
func (c *client) sendText(lines ...string) {
	idx := int(c.trx.Load())
	for _, l := range lines {
		l = tci.Reindex(l, idx)
		select {
		case <-c.done:
			return
		case c.out <- outMsg{text: l}:
			c.ch.lg.Traffic("#%d -> %s", c.id, l)
		default:
			c.close("client is not reading (send queue full)")
			return
		}
	}
}

// sendAudio queues a binary frame, dropping it if the client is falling behind.
func (c *client) sendAudio(b []byte) bool {
	if len(c.out) > cap(c.out)/2 {
		c.mu.Lock()
		c.dropped++
		d := c.dropped
		c.mu.Unlock()
		if d == 1 || d%100 == 0 {
			c.ch.lg.Warn("#%d falling behind, dropped %d audio frames", c.id, d)
		}
		return false
	}
	select {
	case c.out <- outMsg{bin: b}:
		return true
	default:
		return false
	}
}

func (c *client) sendInit() {
	c.sendText(c.ch.initLines()...)
}

// ---- RX audio ----

func (c *client) pushRX(s []float32) {
	c.mu.Lock()
	x := c.rxRs.Process(s)
	if c.chans == 1 {
		m := make([]float32, len(x)/2)
		for i := range m {
			m[i] = (x[2*i] + x[2*i+1]) / 2
		}
		x = m
	}
	c.rxAcc = append(c.rxAcc, x...)
	n := c.samples - c.samples%c.chans
	h := tci.Header{Receiver: uint32(c.trx.Load()), SampleRate: uint32(c.rate), Format: c.format, Type: tci.StreamRXAudio, Channels: uint32(c.chans)}
	var frames [][]byte
	for len(c.rxAcc) >= n {
		frames = append(frames, tci.Encode(h, c.rxAcc[:n]))
		c.rxAcc = c.rxAcc[n:]
	}
	if len(c.rxAcc) == 0 {
		c.rxAcc = nil
	}
	c.mu.Unlock()
	for _, f := range frames {
		c.sendAudio(f)
	}
}

// ---- incoming ----

func (c *client) handleBinary(data []byte) {
	h, err := tci.ReadHeader(data)
	if err != nil {
		return
	}
	if h.Type != tci.StreamTXAudio {
		return
	}
	c.ch.b.txAudio(c, h, tci.Decode(h, data[tci.HeaderSize:]))
}

// toStereo48k converts client TX audio to the stereo 48 kHz used internally.
func (c *client) toStereo48k(h tci.Header, s []float32) []float32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	chans := int(h.Channels)
	if chans != 1 && chans != 2 {
		chans = c.chans
	}
	// Only TCI rates are accepted: an arbitrary header rate (say 1 Hz) would
	// make the resampler allocate hundreds of MB per packet.
	rate := int(h.SampleRate)
	if !validRate(rate) {
		rate = c.rate
	}
	if chans == 1 {
		st := make([]float32, len(s)*2)
		for i, v := range s {
			st[2*i], st[2*i+1] = v, v
		}
		s = st
	}
	if rate == audio.Rate {
		return s
	}
	if c.txRs == nil || c.txRsKey != rate {
		c.txRs, c.txRsKey = audio.NewResampler(rate, audio.Rate, 2), rate
	}
	return c.txRs.Process(s)
}

// maxTRX is the number of transceiver indices advertised (TRX_COUNT). Each
// port serves one slice under every index, so a client configured as RX1 or
// RX2 works on any port.
const maxTRX = 2

func validRate(r int) bool { return r == 8000 || r == 12000 || r == 24000 || r == 48000 }

// chronoFrame is the TX_CHRONO request for one block in the client's format.
func (c *client) chronoFrame() (frame []byte, frames48k int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.samples - c.samples%c.chans
	h := tci.Header{Receiver: uint32(c.trx.Load()), SampleRate: uint32(c.rate), Format: c.format, Type: tci.StreamTXChrono, Channels: uint32(c.chans)}
	frames48k = n / c.chans * audio.Rate / c.rate
	return tci.Encode(h, make([]float32, n)), frames48k
}

func (c *client) txBufferMs() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.txBufMs
}

func (c *client) handleText(frame string) {
	if c.ch.lg.TrafficOn() {
		s := strings.TrimSpace(frame)
		if len(s) > 400 { // a client may send up to 1 MB; keep the log usable
			s = s[:400] + fmt.Sprintf("… (%d bytes)", len(frame))
		}
		c.ch.lg.Traffic("#%d <- %s", c.id, s)
	}
	for _, cmd := range tci.Parse(frame) {
		c.dispatch(cmd)
	}
}

func atoi(s string) (int, bool) {
	v, err := strconv.Atoi(s)
	return v, err == nil
}

func (c *client) dispatch(cmd tci.Command) {
	ch, b := c.ch, c.ch.b
	a := cmd.Args
	v := ch.currentView()
	// needSlice guards set commands; it logs and returns -1 when the slice is
	// closed. A slice that is missing only briefly (the radio reshuffling TX
	// assignment) is waited for rather than dropping the client's command.
	needSlice := func() int {
		idx := ch.sliceIndex()
		if idx < 0 && ch.waitPresent(setWait) {
			idx = ch.sliceIndex()
		}
		if idx < 0 {
			ch.lg.Warn("#%d %s ignored: Slice %s is not open", c.id, cmd.Raw, ch.cfg.Slice)
		}
		return idx
	}
	// Learn which transceiver index the client uses (RX1 = 0, RX2 = 1, ...).
	if tci.IsIndexed(cmd.Name) && len(a) >= 1 {
		if n, ok := atoi(a[0]); ok && n >= 0 && n < maxTRX {
			if old := c.trx.Swap(int32(n)); old != int32(n) {
				ch.lg.Info("#%d uses TCI receiver %d (RX%d); it is served Slice %s", c.id, n, n+1, ch.cfg.Slice)
			}
		}
	}
	switch cmd.Name {
	case "rx_enable":
		// TCI 1.x command still sent by JTDX and others; receivers are always on.
		if len(a) >= 1 {
			c.sendText(tci.Fmt("rx_enable", 0, true))
		}
	case "vfo":
		if len(a) < 2 {
			return
		}
		if len(a) >= 3 {
			hz, err := strconv.ParseInt(a[2], 10, 64)
			if err != nil || hz <= 0 {
				return
			}
			if a[1] == "1" {
				// Remembered so split can be enabled after VFO B is set.
				ch.mu.Lock()
				ch.split.wanted = hz
				sp := ch.split
				ch.mu.Unlock()
				if sp.on {
					b.radio.Tune(sp.idx, hz, b.resyncOnError(ch))
					ch.pinAndBroadcast(c, "txfreq", hz, tci.Fmt("vfo", 0, 1, hz))
					return
				}
			} else if idx := needSlice(); a[1] == "0" && idx >= 0 {
				b.radio.Tune(idx, hz, b.resyncOnError(ch))
				echo := []string{tci.Fmt("vfo", 0, 0, hz), tci.Fmt("dds", 0, hz)}
				if !ch.splitInfo().on {
					echo = freqLines(hz)
				}
				ch.pinAndBroadcast(c, "freq", hz, echo...)
				return
			}
		}
		cur := ch.currentView()
		if a[1] == "1" {
			c.sendText(tci.Fmt("vfo", 0, 1, cur.vfoB()))
			return
		}
		c.sendText(tci.Fmt("vfo", 0, a[1], cur.Freq))
	case "dds":
		// DDS is documented (and advertised to clients) as read-only: it
		// must echo without retuning the radio. JTDX's "Fake It" split sends
		// DDS sets to nudge its own TX audio centering without touching the
		// real VFO; tuning on these (as this code used to, and as Hamlib's
		// "DDS then VFO" sequencing originally motivated) made the rig's
		// actual frequency creep with every nudge. Acknowledge the set to
		// the sender only, without changing the shared view or the radio:
		// Hamlib clients still get a real tune from the VFO set that
		// follows.
		if len(a) >= 2 {
			if hz, err := strconv.ParseInt(a[1], 10, 64); err == nil && hz > 0 {
				c.sendText(tci.Fmt("dds", 0, hz))
				return
			}
		}
		c.sendText(tci.Fmt("dds", 0, ch.currentView().Freq))
	case "if":
		if len(a) >= 2 {
			c.sendText(tci.Fmt("if", 0, a[1], 0))
		}
	case "modulation":
		if len(a) >= 2 {
			mode, ok := tci.TCIToFlex(a[1])
			if !ok {
				ch.lg.Warn("#%d unsupported mode %q", c.id, a[1])
			} else if idx := needSlice(); idx >= 0 {
				name := tci.FlexToTCI(mode)
				b.radio.SetMode(idx, mode, b.resyncOnError(ch))
				if sp := ch.splitInfo(); sp.on {
					b.radio.SetMode(sp.idx, mode, nil)
				}
				ch.pinAndBroadcast(c, "mode", name, tci.Fmt("modulation", 0, name))
				return
			}
		}
		c.sendText(tci.Fmt("modulation", 0, ch.currentView().Mode))
	case "rx_filter_band":
		if len(a) >= 3 {
			lo, ok1 := atoi(a[1])
			hi, ok2 := atoi(a[2])
			if idx := needSlice(); ok1 && ok2 && idx >= 0 {
				b.radio.SetFilter(idx, lo, hi)
				return // the radio's status update is echoed to everyone
			}
		}
		cur := ch.currentView()
		c.sendText(tci.Fmt("rx_filter_band", 0, cur.FLo, cur.FHi))
	case "trx", "tune":
		if len(a) < 2 {
			c.sendText(tci.Fmt(cmd.Name, 0, pinnable[cmd.Name].get(&v)))
			return
		}
		on, ok := tci.ParseBool(a[1])
		if !ok {
			return
		}
		tune := cmd.Name == "tune"
		if on {
			tciAudio := !tune && len(a) >= 3 && strings.EqualFold(a[2], "tci")
			if err := b.requestTX(c, tciAudio, tune); err != nil {
				ch.lg.Warn("#%d %s refused: %v", c.id, strings.ToUpper(cmd.Name), err)
				c.sendText(tci.Fmt(cmd.Name, 0, false))
				return
			}
		} else if tune {
			b.unkeyRequest(c, "client ended tune")
		} else {
			b.unkeyRequest(c, "client unkeyed")
		}
		ch.pinAndBroadcast(c, cmd.Name, on, tci.Fmt(cmd.Name, 0, on))
	case "drive", "tune_drive":
		if len(a) >= 2 {
			if p, ok := atoi(a[1]); ok && p >= 0 && p <= 100 {
				own := b.radio.Snapshot().OwnStation
				if own {
					b.ownDrive.Store(true)
				}
				p = b.ownPower(own, p)
				key := map[string]string{"drive": "rfpower", "tune_drive": "tunepower"}[cmd.Name]
				b.radio.SetTransmit(key + "=" + strconv.Itoa(p))
				ch.pinAndBroadcast(c, cmd.Name, p, tci.Fmt(cmd.Name, 0, p))
				return
			}
		}
		c.sendText(tci.Fmt(cmd.Name, 0, pinnable[cmd.Name].get(&v)))
	case "tx_enable":
		c.sendText(tci.Fmt("tx_enable", 0, v.TXEnable))
	case "split_enable":
		if len(a) >= 2 {
			if on, ok := tci.ParseBool(a[1]); ok {
				if !on {
					if b.keyedOn(ch) {
						ch.lg.Warn("#%d split stays on while transmitting", c.id)
					} else {
						b.endSplit(ch, fmt.Sprintf("client #%d", c.id))
					}
				} else if err := b.enableSplit(ch); err != nil {
					ch.lg.Warn("#%d split refused: %v", c.id, err)
				}
				snap := b.radio.Snapshot()
				ch.sync(&snap)
			}
		}
		c.sendText(tci.Fmt("split_enable", 0, ch.splitInfo().on))
	case "rx_sensors_enable":
		c.setSensors(&c.rxSensors, a)
	case "tx_sensors_enable":
		c.setSensors(&c.txSensors, a)
	case "rx_smeter":
		b.radio.SubscribeMeters()
		if dbm, ok := b.radio.SignalLevel(v.SliceIdx); ok && v.Present {
			ch2 := "0"
			if len(a) >= 2 && a[1] == "1" {
				ch2 = "1"
			}
			c.sendText(tci.Fmt("rx_smeter", 0, ch2, level(dbm)))
		}
	case "cw_macros", "cw_msg":
		c.handleCW(cmd)
	case "cw_macros_stop":
		b.stopCW(c)
	case "cw_macros_speed", "cw_keyer_speed":
		if len(a) >= 1 {
			if n, ok := atoi(a[0]); ok {
				b.setCWSpeed(n)
				return
			}
		}
		c.sendText(tci.Fmt(cmd.Name, b.cwSpeed()))
	case "cw_macros_speed_up", "cw_macros_speed_down":
		if len(a) >= 1 {
			if n, ok := atoi(a[0]); ok && n > 0 && n <= maxWPM {
				if cmd.Name == "cw_macros_speed_down" {
					n = -n
				}
				b.setCWSpeed(b.cwSpeed() + n)
			}
		}
	case "rit_enable", "xit_enable":
		key := strings.TrimSuffix(cmd.Name, "_enable") + "_on"
		if len(a) >= 2 {
			if on, ok := tci.ParseBool(a[1]); ok {
				if idx := needSlice(); idx >= 0 {
					b.radio.SetSlice(idx, key+"="+flex.OnOff(on))
					return
				}
			}
		}
		cur := v.RITOn
		if cmd.Name == "xit_enable" {
			cur = v.XITOn
		}
		c.sendText(tci.Fmt(cmd.Name, 0, cur))
	case "rit_offset", "xit_offset":
		key := strings.TrimSuffix(cmd.Name, "_offset") + "_freq"
		if len(a) >= 2 {
			if hz, ok := atoi(a[1]); ok {
				if idx := needSlice(); idx >= 0 {
					b.radio.SetSlice(idx, key+"="+strconv.Itoa(hz))
					return
				}
			}
		}
		cur := v.RIT
		if cmd.Name == "xit_offset" {
			cur = v.XIT
		}
		c.sendText(tci.Fmt(cmd.Name, 0, cur))
	case "audio_start":
		if !c.audioOn.Swap(true) {
			c.mu.Lock()
			ch.lg.Info("#%d audio start (%d Hz, %s, %d ch, %d samples/packet)", c.id, c.rate, tci.FormatName(c.format), c.chans, c.samples)
			c.mu.Unlock()
		}
		// WSJT-X waits for this echo; without it reports "TCI Audio could not be switched on".
		c.sendText(tci.Fmt("audio_start", 0))
		ch.updateCapture()
	case "audio_stop":
		if c.audioOn.Swap(false) {
			ch.lg.Info("#%d audio stop", c.id)
		}
		c.sendText(tci.Fmt("audio_stop", 0))
		ch.updateCapture()
	case "audio_samplerate":
		if len(a) >= 1 {
			if r, ok := atoi(a[0]); ok && validRate(r) {
				c.mu.Lock()
				c.rate = r
				if !c.samplesSet {
					c.samples = map[int]int{48000: 2048, 24000: 1024, 12000: 512, 8000: 256}[r]
				}
				c.rxRs = audio.NewResampler(audio.Rate, r, 2)
				c.rxAcc = nil
				c.mu.Unlock()
				c.sendText(tci.Fmt("audio_samplerate", r))
			} else {
				ch.lg.Warn("#%d unsupported audio sample rate %q", c.id, a[0])
			}
		}
	case "audio_stream_sample_type":
		if len(a) >= 1 {
			if f, ok := tci.FormatByName(a[0]); ok {
				c.mu.Lock()
				c.format = f
				c.mu.Unlock()
				c.sendText(tci.Fmt(cmd.Name, tci.FormatName(f)))
			}
		}
	case "audio_stream_channels":
		if len(a) >= 1 {
			if n, ok := atoi(a[0]); ok && (n == 1 || n == 2) {
				c.mu.Lock()
				c.chans = n
				c.rxAcc = nil
				c.mu.Unlock()
				c.sendText(tci.Fmt(cmd.Name, n))
			}
		}
	case "audio_stream_samples":
		if len(a) >= 1 {
			if n, ok := atoi(a[0]); ok && n >= 100 && n <= 2048 {
				c.mu.Lock()
				c.samples, c.samplesSet = n, true
				c.rxAcc = nil
				c.mu.Unlock()
				c.sendText(tci.Fmt(cmd.Name, n))
			}
		}
	case "tx_stream_audio_buffering":
		if len(a) >= 1 {
			if n, ok := atoi(a[0]); ok && n >= 50 && n <= 500 {
				c.mu.Lock()
				c.txBufMs = n
				c.mu.Unlock()
				c.sendText(tci.Fmt(cmd.Name, n))
			}
		}
	case "spot", "spot_delete", "spot_clear":
		if !b.cfg.Get().Spots {
			ch.lg.Debug("#%d %s ignored (spots are turned off in Settings)", c.id, cmd.Raw)
			return
		}
		switch cmd.Name {
		case "spot":
			b.addSpot(c, a)
		case "spot_delete":
			if len(a) >= 1 {
				b.deleteSpot(c, a[0])
			}
		case "spot_clear":
			ch.lg.Info("#%d cleared %d TCI spots", c.id, b.ClearSpots())
		}
	case "start", "stop":
		ch.lg.Debug("#%d %s ignored (radio power is not controlled over TCI)", c.id, cmd.Name)
	default:
		if !c.ignored[cmd.Name] && len(c.ignored) < 64 { // bounded: names come from the client
			c.ignored[cmd.Name] = true
			ch.lg.Info("#%d ignoring unsupported command %s (logged once)", c.id, strings.ToUpper(cmd.Name))
		}
	}
}

// ClientStatus is shown in the UI.
type ClientStatus struct {
	ID       int    `json:"id"`
	Remote   string `json:"remote"`
	Audio    bool   `json:"audio"`
	Rate     int    `json:"rate"`
	Format   string `json:"format"`
	Channels int    `json:"channels"`
	TX       bool   `json:"tx"`
}

// status must not be called with the bridge lock held (lock order is
// bridge -> client).
func (c *client) status() ClientStatus {
	tx := c.ch.b.isTXOwner(c)
	c.mu.Lock()
	defer c.mu.Unlock()
	return ClientStatus{
		ID: c.id, Remote: c.remote, Audio: c.audioOn.Load(), Rate: c.rate,
		Format: tci.FormatName(c.format), Channels: c.chans, TX: tx,
	}
}
