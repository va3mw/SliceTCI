package flex

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestMeters(t *testing.T) {
	r := &Radio{}
	r.applyMeters(`21.src=SLC#21.num=1#21.nam=LEVEL#21.unit=dBm#15.src=TX-#15.num=1#15.nam=FWDPWR#15.unit=dBm#17.src=TX-#17.num=3#17.nam=SWR#17.unit=SWR#`)
	values := func(id uint16, raw int16) []byte {
		b := make([]byte, 4)
		binary.BigEndian.PutUint16(b, id)
		binary.BigEndian.PutUint16(b[2:], uint16(raw))
		return b
	}
	var pkt []byte
	pkt = append(pkt, values(21, -73*128)...)
	pkt = append(pkt, values(15, 50*128)...) // 50 dBm = 100 W
	pkt = append(pkt, values(17, 192)...)    // 1.5
	pkt = append(pkt, values(99, 1)...)      // unknown id
	r.applyMeterValues(pkt)

	if v, ok := r.SignalLevel(1); !ok || v != -73 {
		t.Fatalf("signal level %v %v", v, ok)
	}
	if _, ok := r.SignalLevel(0); ok {
		t.Fatal("slice 0 has no meter")
	}
	m, ok := r.TXMeters()
	if !ok || math.Abs(m.Watts-100) > 0.01 || m.SWR != 1.5 {
		t.Fatalf("tx meters %+v %v", m, ok)
	}
	r.applyMeters("21 removed")
	if _, ok := r.SignalLevel(1); ok {
		t.Fatal("removed meter still read")
	}
}
