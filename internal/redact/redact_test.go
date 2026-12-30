package redact

import (
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	r := New()
	r.Address("192.168.1.99", "this PC")
	r.Address("203.0.113.7", "radio's public address")
	r.Word("Shack Flex", "radio name")
	r.Word("Shack", "computer name")
	r.Word("N0CALL", "callsign")
	r.Word("Al", "user name") // too short to be safe
	cases := [][2]string{
		{"listening on 192.168.1.99:4992", "listening on [network 1, this PC]:4992"},
		{"refused 192.168.1.50 on port 4992", "refused [network 1, device 1] on port 4992"},
		{"again 192.168.1.50, other 10.8.0.4", "again [network 1, device 1], other [network 2, device 1]"},
		{"dial tcp 203.0.113.7:4994: timeout", "dial tcp [radio's public address]:4994: timeout"},
		{"dial tcp 198.51.100.3:443: refused", "dial tcp [public address 1]:443: refused"},
		{"[2001:db8::12]:443 and fe80::1", "[[public address 2]]:443 and [network 3, device 1]"},
		{"radio 1234-5678-6600-9012 of n0call-2", "radio [serial] of [callsign]-2"},
		{`settings in C:\Users\Al Smith\AppData\Roaming\SliceLink`, `settings in C:\Users\[user]\AppData\Roaming\SliceLink`},
		{"SHACK FLEX on shack", "[radio name] on [computer name]"},
		{"signed in as a.b+c@mail.example.org.", "signed in as [email]."},
		{"token " + strings.Repeat("aB3_", 12) + ".x9.y-z end", "token [long code] end"},
		{"adapter 00:1A:2b:3c:4d:5e", "adapter [hardware address]"},
		{"15:04:05.123 WARN firmware 4.4.5.42331 port 127.0.0.1:4992", "15:04:05.123 WARN firmware 4.4.5.42331 port 127.0.0.1:4992"},
		{`found FLEX-6600M "Lake House" serial 1`, `found FLEX-6600M "[radio name]" serial 1`},
		{"heard VE3ABC/P, W1AW and 9A1AA in FT8, SO2R on DAX1", "heard [callsign]/P, [callsign] and [callsign] in FT8, SO2R on DAX1"},
		{"API version 1.4.0.0", "API version 1.4.0.0"},
		{"Also shackles; client handle 0x1A2B3C4D after 1m2.5s", "Also shackles; client handle 0x1A2B3C4D after 1m2.5s"},
	}
	for _, c := range cases {
		if got := r.Text(c[0]); got != c[1] {
			t.Errorf("%q\n got %q\nwant %q", c[0], got, c[1])
		}
	}
}
