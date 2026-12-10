package bridge

import (
	"fmt"
	"math"
	"time"

	"github.com/va3mw/SliceTCI/internal/tci"
)

// TCI sensor notifications from the radio's meters.

const (
	minSensorEvery     = 30 * time.Millisecond
	maxSensorEvery     = time.Second
	defaultSensorEvery = 200 * time.Millisecond
)

// sensorState is one client's subscription, guarded by client.mu.
type sensorState struct {
	on    bool
	every time.Duration
	next  time.Time
	last  string  // last RX level sent; it is only sent on change
	peakW float64 // highest forward power since the last TX report
}

// setSensors handles RX_SENSORS_ENABLE / TX_SENSORS_ENABLE args.
func (c *client) setSensors(s *sensorState, args []string) {
	if len(args) < 1 {
		return
	}
	on, ok := tci.ParseBool(args[0])
	if !ok {
		return
	}
	every := defaultSensorEvery
	if len(args) >= 2 {
		if ms, ok := atoi(args[1]); ok {
			every = min(max(time.Duration(ms)*time.Millisecond, minSensorEvery), maxSensorEvery)
		}
	}
	c.mu.Lock()
	*s = sensorState{on: on, every: every}
	c.mu.Unlock()
	if on {
		c.ch.b.radio.SubscribeMeters()
	}
}

func level(v float64) string { return fmt.Sprintf("%.1f", math.Round(v*10)/10) }

func (b *Bridge) sensorLoop() {
	t := time.NewTicker(minSensorEvery)
	defer t.Stop()
	for {
		select {
		case <-b.quit:
			return
		case now := <-t.C:
			for _, ch := range b.channelList() {
				ch.sendSensors(now)
			}
		}
	}
}

func (ch *Channel) sendSensors(now time.Time) {
	ch.mu.Lock()
	cl := ch.clientList()
	v := ch.last
	ch.mu.Unlock()
	for _, c := range cl {
		c.mu.Lock()
		wanted := c.rxSensors.on || c.txSensors.on
		c.mu.Unlock()
		if !wanted {
			continue
		}
		r := ch.b.radio
		r.SubscribeMeters() // a no-op once subscribed; needed after a reconnect
		var lines []string
		dbm, haveRX := 0.0, false
		if v.Present {
			dbm, haveRX = r.SignalLevel(v.SliceIdx)
		}
		tx, haveTX := r.TXMeters()
		keyed := v.TRX || v.Tune
		c.mu.Lock()
		if s := &c.rxSensors; s.on && haveRX && !now.Before(s.next) {
			s.next = now.Add(s.every)
			if l := level(dbm); l != s.last {
				s.last = l
				lines = append(lines, tci.Fmt("rx_sensors", 0, l), tci.Fmt("rx_channel_sensors", 0, 0, l))
			}
		}
		if s := &c.txSensors; s.on && haveTX && keyed {
			s.peakW = max(s.peakW, tx.Watts)
			if !now.Before(s.next) {
				s.next = now.Add(s.every)
				lines = append(lines, tci.Fmt("tx_sensors", 0, level(tx.MicDBFS), level(tx.Watts), level(s.peakW), level(tx.SWR)))
				s.peakW = 0
			}
		} else if !keyed {
			s.peakW = 0
		}
		c.mu.Unlock()
		if len(lines) > 0 {
			c.sendText(lines...)
		}
	}
}
