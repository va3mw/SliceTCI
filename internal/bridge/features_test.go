package bridge

import (
	"testing"
	"time"

	"github.com/va3mw/SliceTCI/internal/config"
)

func featureClient(t *testing.T, port int) (*fakeRadio, *Bridge, *tciClient) {
	t.Helper()
	radio, b := newTestBridge(t, port, nil)
	startTestBridge(t, radio, b)
	time.Sleep(200 * time.Millisecond)
	radio.push("S0000ABCD|slice 0 pan=0x40000000 txant=ANT2")
	c := dialTCI(t, "127.0.0.1", port)
	c.expect(t, "ready;", 3*time.Second)
	return radio, b, c
}

func TestSplit(t *testing.T) {
	radio, _, c := featureClient(t, 50961)

	c.send("SPLIT_ENABLE:0,true;")
	radio.expect(t, "slice create pan=0x40000000 freq=14.074000 mode=DIGU txant=ANT2", 2*time.Second)
	// The fake gave the slice ANT1: it must be moved to the RX slice's antenna.
	radio.expect(t, "slice set 1 txant=ANT2", 2*time.Second)
	radio.expect(t, "slice set 1 tx=1", 2*time.Second)
	c.expect(t, "split_enable:0,true;", 2*time.Second)

	c.send("VFO:0,1,14076000;")
	radio.expect(t, "slice tune 1 14.076000", time.Second)
	c.expect(t, "vfo:0,1,14076000;", time.Second)
	c.send("VFO:0,0;")
	c.expect(t, "vfo:0,0,14074000;", time.Second)

	// Keying transmits on the split slice, not the receive slice.
	c.send("TRX:0,true;")
	radio.expect(t, "xmit 1", time.Second)
	if radio.sent("slice set 0 tx=1") {
		t.Error("TX was moved back to the receive slice while split")
	}
	c.send("SPLIT_ENABLE:0,false;")
	c.expect(t, "split_enable:0,true;", time.Second) // refused while keyed
	c.send("TRX:0,false;")
	radio.expect(t, "xmit 0", time.Second)

	c.send("SPLIT_ENABLE:0,false;")
	radio.expect(t, "slice set 0 tx=1", time.Second)
	radio.expect(t, "slice remove 1", time.Second)
	c.expect(t, "split_enable:0,false;", time.Second)
}

func TestSplitSliceRemovedOnDisconnect(t *testing.T) {
	radio, _, c := featureClient(t, 50962)
	c.send("VFO:0,1,14080000;") // VFO B before split is remembered
	c.send("SPLIT_ENABLE:0,true;")
	radio.expect(t, "slice create pan=0x40000000 freq=14.080000 mode=DIGU txant=ANT2", 2*time.Second)
	c.expect(t, "split_enable:0,true;", 2*time.Second)
	c.conn.Close()
	radio.expect(t, "slice remove 1", 2*time.Second)
}

func TestSensors(t *testing.T) {
	radio, _, c := featureClient(t, 50963)
	c.send("RX_SENSORS_ENABLE:true,50;TX_SENSORS_ENABLE:true,50;")
	radio.expect(t, "sub meter all", time.Second)
	radio.expect(t, "meter list", time.Second)
	time.Sleep(100 * time.Millisecond)
	radio.meters(21, -73*128)
	c.expect(t, "rx_sensors:0,-73.0;", time.Second)

	c.send("TRX:0,true;")
	radio.expect(t, "xmit 1", time.Second)
	c.expect(t, "trx:0,true;", time.Second)
	time.Sleep(100 * time.Millisecond)
	radio.meters(15, 50*128, 17, 192)
	c.expect(t, "tx_sensors:0,-150.0,100.0,100.0,1.5;", time.Second)
	c.send("TRX:0,false;")
}

// TestSplitTXSliceClosed: closing the split TX slice while keyed unkeys.
func TestSplitTXSliceClosed(t *testing.T) {
	radio, _, c := featureClient(t, 50966)
	c.send("SPLIT_ENABLE:0,true;")
	c.expect(t, "split_enable:0,true;", 2*time.Second)
	c.send("TRX:0,true;")
	radio.expect(t, "xmit 1", time.Second)
	radio.push("S0000ABCD|slice 1 in_use=0")
	radio.expect(t, "xmit 0", 2*time.Second)
}

// TestSplitLeavesOtherTransmissionAlone: ending split while the radio is on
// the air must not move the TX flag.
func TestSplitLeavesOtherTransmissionAlone(t *testing.T) {
	radio, _, c := featureClient(t, 50967)
	c.send("SPLIT_ENABLE:0,true;")
	c.expect(t, "split_enable:0,true;", 2*time.Second)
	time.Sleep(200 * time.Millisecond) // let the TX flag report arrive first
	radio.push("S0000ABCD|slice 1 tx=0")
	radio.push("S0|interlock tx_client_handle=0x11111111 state=TRANSMITTING reason= source=MIC tx_allowed=1 amplifier=")
	time.Sleep(200 * time.Millisecond)
	c.send("SPLIT_ENABLE:0,false;")
	radio.expect(t, "slice remove 1", 4*time.Second)
	if radio.sent("slice set 0 tx=1") {
		t.Error("moved the TX flag during a transmission")
	}
}

// xitClient is a client of a bridge set to split by XIT.
func xitClient(t *testing.T, port int) (*fakeRadio, *Bridge, *tciClient) {
	t.Helper()
	radio, b, c := featureClient(t, port)
	b.cfg.Update(func(cc *config.Config) { cc.SplitMethod = config.SplitXIT })
	return radio, b, c
}

func TestSplitXIT(t *testing.T) {
	radio, _, c := xitClient(t, 50968)

	c.send("VFO:0,1,14076000;")
	c.send("SPLIT_ENABLE:0,true;")
	radio.expect(t, "slice set 0 xit_freq=2000 xit_on=1", 2*time.Second)
	c.expect(t, "split_enable:0,true;", 2*time.Second)

	c.send("VFO:0,1,14077500;")
	radio.expect(t, "slice set 0 xit_freq=3500", time.Second)
	c.expect(t, "vfo:0,1,14077500;", time.Second)

	// Moving VFO A keeps VFO B where it was.
	c.send("VFO:0,0,14075000;")
	radio.expect(t, "slice set 0 xit_freq=2500", time.Second)

	c.send("TRX:0,true;")
	radio.expect(t, "xmit 1", time.Second)
	c.send("TRX:0,false;")
	radio.expect(t, "xmit 0", time.Second)

	c.send("SPLIT_ENABLE:0,false;")
	radio.expect(t, "slice set 0 xit_freq=0 xit_on=0", 2*time.Second)
	c.expect(t, "split_enable:0,false;", 2*time.Second)
	if radio.sent("slice create") || radio.sent("slice remove 1") {
		t.Error("XIT split touched a second slice")
	}
}

// TestSplitXITOutOfRange: a TX frequency XIT cannot reach blocks transmit.
func TestSplitXITOutOfRange(t *testing.T) {
	radio, _, c := xitClient(t, 50969)
	c.send("SPLIT_ENABLE:0,true;")
	c.expect(t, "split_enable:0,true;", 2*time.Second)
	c.send("VFO:0,1,14250000;")
	c.send("TRX:0,true;")
	c.expect(t, "trx:0,false;", time.Second)
	if radio.sent("xmit 1") {
		t.Fatal("transmitted with a TX frequency out of XIT range")
	}
	// VFO A moving within reach applies the waiting VFO B.
	c.send("VFO:0,0,14200000;")
	radio.expect(t, "slice set 0 xit_freq=50000", time.Second)
	c.send("TRX:0,true;")
	radio.expect(t, "xmit 1", time.Second)
	c.send("TRX:0,false;")
}

// TestSplitXITRestored: the operator's own XIT comes back when the client
// goes, and turning XIT off on the radio ends the split.
func TestSplitXITRestored(t *testing.T) {
	radio, b, c := xitClient(t, 50970)
	radio.push("S0000ABCD|slice 0 xit_on=1 xit_freq=700")
	time.Sleep(200 * time.Millisecond)
	c.send("SPLIT_ENABLE:0,true;")
	c.expect(t, "split_enable:0,true;", 2*time.Second)
	radio.push("S0000ABCD|slice 0 xit_on=0")
	c.expect(t, "split_enable:0,false;", 2*time.Second)

	radio.push("S0000ABCD|slice 0 xit_on=1 xit_freq=700")
	time.Sleep(200 * time.Millisecond)
	c.send("VFO:0,1,14075000;SPLIT_ENABLE:0,true;")
	radio.expect(t, "slice set 0 xit_freq=1000 xit_on=1", 2*time.Second)
	c.expect(t, "split_enable:0,true;", 2*time.Second)
	c.conn.Close()
	radio.expect(t, "slice set 0 xit_freq=700 xit_on=1", 3*time.Second)
	if b.channelList()[0].splitInfo().on {
		t.Error("split still on")
	}
}
