package flex

import (
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"time"
)

// Meters follow the SmartSDR "Metering Protocol": definitions arrive as text
// (id.field=value, '#' separated) and values as VITA-49 packets.

type meterDef struct {
	src, name, unit string
	num             int
}

type meterValue struct {
	v  float64
	at time.Time
}

type meterTable struct {
	subscribed bool
	defs       map[int]*meterDef
	values     map[int]meterValue
}

// meterStale is how old a reading may be and still be reported.
const meterStale = 2 * time.Second

// SubscribeMeters asks the radio for meter data, once per session.
func (r *Radio) SubscribeMeters() {
	r.mu.Lock()
	done := r.meters.subscribed || !r.connected
	if !done {
		r.meters.subscribed = true
	}
	r.mu.Unlock()
	if done {
		return
	}
	r.Command("sub meter all", nil)
	r.Command("meter list", func(code uint32, msg string) {
		if code == 0 {
			r.applyMeters(strings.TrimPrefix(msg, "meter "))
		}
	})
}

// applyMeters reads "17.src=TX-#17.num=3#17.nam=SWR#..." or "17 removed".
func (r *Radio) applyMeters(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id, ok := strings.CutSuffix(strings.TrimSpace(s), " removed"); ok {
		if n, err := strconv.Atoi(id); err == nil {
			delete(r.meters.defs, n)
			delete(r.meters.values, n)
		}
		return
	}
	for _, f := range strings.Split(s, "#") {
		idText, rest, ok := strings.Cut(f, ".")
		if !ok {
			continue
		}
		id, err := strconv.Atoi(strings.TrimSpace(idText))
		field, value, ok := strings.Cut(rest, "=")
		if err != nil || !ok {
			continue
		}
		if r.meters.defs == nil {
			r.meters.defs = map[int]*meterDef{}
		}
		d := r.meters.defs[id]
		if d == nil {
			d = &meterDef{}
			r.meters.defs[id] = d
		}
		value = strings.Trim(value, `"`)
		switch field {
		case "src":
			d.src = value
		case "num":
			d.num, _ = strconv.Atoi(value)
		case "nam":
			d.name = value
		case "unit":
			d.unit = value
		}
	}
}

// meterScale is the divisor that turns a raw 16-bit reading into its unit.
func meterScale(unit string) float64 {
	switch strings.ToLower(unit) {
	case "dbm", "dbfs", "db", "swr":
		return 128
	case "volts", "amps":
		return 256
	case "degc", "degf":
		return 64
	}
	return 1
}

func (r *Radio) applyMeterValues(b []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for ; len(b) >= 4; b = b[4:] {
		id := int(binary.BigEndian.Uint16(b))
		d := r.meters.defs[id]
		if d == nil {
			continue // no definition yet: the unit is unknown
		}
		if r.meters.values == nil {
			r.meters.values = map[int]meterValue{}
		}
		v := float64(int16(binary.BigEndian.Uint16(b[2:]))) / meterScale(d.unit)
		r.meters.values[id] = meterValue{v, now}
	}
}

// meter returns a fresh reading. src is a prefix ("SLC", "TX"); num < 0
// matches any source number. Called with r.mu held.
func (r *Radio) meter(src, name string, num int) (float64, bool) {
	for id, d := range r.meters.defs {
		if d.name != name || !strings.HasPrefix(d.src, src) || (num >= 0 && d.num != num) {
			continue
		}
		if v, ok := r.meters.values[id]; ok && time.Since(v.at) < meterStale {
			return v.v, true
		}
	}
	return 0, false
}

// SignalLevel is the S-meter of a slice: signal in the filter passband, dBm.
func (r *Radio) SignalLevel(slice int) (float64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.meter("SLC", "LEVEL", slice)
}

// TXMeters is what the transmitter reports.
type TXMeters struct {
	MicDBFS float64
	Watts   float64
	SWR     float64
}

// TXMeters returns the transmit readings; ok is false without a fresh
// forward power reading.
func (r *Radio) TXMeters() (m TXMeters, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fwd, ok := r.meter("TX", "FWDPWR", -1)
	if !ok {
		return m, false
	}
	m.Watts = math.Pow(10, (fwd-30)/10) // dBm to watts
	m.SWR = 1
	if v, ok := r.meter("TX", "SWR", -1); ok && v >= 1 {
		m.SWR = v
	}
	m.MicDBFS = -150
	if v, ok := r.meter("", "MICPEAK", -1); ok {
		m.MicDBFS = v
	}
	return m, true
}
