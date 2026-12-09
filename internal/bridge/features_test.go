package bridge

import (
	"strings"
	"testing"
	"time"

	"github.com/va3mw/SliceTCI/internal/config"
	"github.com/va3mw/SliceTCI/internal/flex"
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

func TestCWMacros(t *testing.T) {
	radio, b, c := featureClient(t, 50964)

	// Not in CW mode: nothing is sent.
	c.send("CW_MACROS:0,TEST;")
	time.Sleep(200 * time.Millisecond)
	if radio.sent(`cwx send "TEST"`) {
		t.Fatal("sent CW in a data mode")
	}
	radio.push("S0000ABCD|slice 0 mode=CW")
	time.Sleep(200 * time.Millisecond)

	// Speed markers and quotes are dropped; ~ is a comma.
	c.send(`CW_MACROS:0,>cq~ "de" <va3mw;`)
	radio.expect(t, "cwx send \"CQ,\x7fDE\x7fVA3MW\"", time.Second) // spaces go as byte 0x7F
	radio.push("S0|interlock tx_client_handle=0x11111111 state=TRANSMITTING reason= source=SW tx_allowed=1 amplifier=")

	// A second client may not transmit meanwhile.
	other := dialTCI(t, "127.0.0.1", 50964)
	other.expect(t, "ready;", 3*time.Second)
	other.send("TRX:0,true;")
	time.Sleep(200 * time.Millisecond)
	if radio.sent("xmit 1") {
		t.Fatal("a second client keyed during CW")
	}

	radio.push("S0|cwx sent=130")
	c.expect(t, "cw_macros_empty:0;", time.Second)
	radio.push("S0|interlock tx_client_handle=0x00000000 state=READY reason= source= tx_allowed=1 amplifier=")
	for deadline := time.Now().Add(3 * time.Second); b.keyedOn(b.channelList()[0]); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("CW did not release the transmitter")
		}
	}
	if radio.sent("cwx clear") {
		t.Error("cleared the keyer after a normal finish")
	}

	// CW_MSG replaces what is queued.
	c.send("CW_MACROS:0,CQ;")
	radio.expect(t, "cwx send \"CQ\"", time.Second)
	c.send("CW_MSG:0,TU,RA6LH,599;")
	radio.expect(t, "cwx clear", time.Second)
	c.send("CW_MACROS_STOP;")
	radio.expect(t, "xmit 0", time.Second)

	// Disconnecting mid-message empties the keyer and unkeys.
	c.send("CW_MACROS:0,AGN;")
	radio.expect(t, `cwx send "AGN"`, time.Second)
	c.conn.Close()
	radio.expect(t, "cwx clear", time.Second)
	radio.expect(t, "xmit 0", time.Second)
}

func TestCWText(t *testing.T) {
	text, _, end := cwMessage("_", "ra6lh$2", "599")
	if text != "RA6LH RA6LH 599" || end != 10 {
		t.Errorf("%q %d", text, end)
	}
	if got, _ := cwText("a\"\r\nxmit 1|SK|"); strings.ContainsAny(got, "\"\r\n|") {
		t.Errorf("unsafe text %q", got)
	}
}

func TestOwnStation(t *testing.T) {
	oldWait, oldDelay := flex.OwnStationWait, ownSliceDelay
	flex.OwnStationWait, ownSliceDelay = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { flex.OwnStationWait, ownSliceDelay = oldWait, oldDelay })

	const port = 50965
	radio, b := newTestBridge(t, port, func(c *config.Config) { c.OwnStation = true })
	radio.noStation.Store(true)
	b.Start()
	t.Cleanup(b.Shutdown)
	if err := b.Connect("", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	radio.expect(t, "client gui", 3*time.Second)
	radio.expect(t, "client station SliceTCI", time.Second)
	radio.expect(t, "slice create freq=14.074000 mode=DIGU", 3*time.Second)
	time.Sleep(300 * time.Millisecond)
	if got := b.cfg.Get().OwnClientID; got != "1111-2222" {
		t.Errorf("client id %q not saved", got)
	}
	radio.push("S0000ABCD|transmit rfpower=100 tunepower=100")
	time.Sleep(200 * time.Millisecond)

	c := dialTCI(t, "127.0.0.1", port)
	c.expect(t, "ready;", 3*time.Second)
	// No antenna chosen: receive only.
	c.send("TRX:0,true;")
	c.expect(t, "trx:0,false;", time.Second)
	if radio.sent("xmit 1") || radio.sent("transmit set rfpower=100") {
		t.Fatal("transmitted, or raised power, without an antenna chosen")
	}

	b.cfg.Update(func(cc *config.Config) { cc.OwnTXAnt, cc.OwnMaxPower = "ANT2", 25 })
	c.send("DRIVE:0,90;")
	radio.expect(t, "transmit set rfpower=25", time.Second)
	radio.push("S0000ABCD|transmit rfpower=100 tunepower=100")
	time.Sleep(pinHold + 100*time.Millisecond)
	c.send("TRX:0,true;")
	radio.expect(t, "slice set 0 txant=ANT2", time.Second)
	radio.expect(t, "transmit set rfpower=25", time.Second)
	radio.expect(t, "transmit set tunepower=25", time.Second)
	radio.expect(t, "xmit 1", time.Second)
	c.send("TRX:0,false;")
	radio.expect(t, "xmit 0", time.Second)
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
	radio.push("S0000ABCD|slice 1 tx=0")
	radio.push("S0|interlock tx_client_handle=0x11111111 state=TRANSMITTING reason= source=MIC tx_allowed=1 amplifier=")
	time.Sleep(200 * time.Millisecond)
	c.send("SPLIT_ENABLE:0,false;")
	radio.expect(t, "slice remove 1", time.Second)
	if radio.sent("slice set 0 tx=1") {
		t.Error("moved the TX flag during a transmission")
	}
}
