# SliceTCI

A TCI (Transceiver Control Interface) server for FlexRadio on Windows. TCI clients such as WSJT-X connect over a WebSocket on localhost. SliceTCI controls the slice through the SmartSDR TCP API. It takes the audio **directly from the radio** as VITA-49 DAX streams over UDP, so neither SmartSDR DAX nor the Windows DAX sound devices are needed. It is the "one connection instead of CAT + DAX" setup from the TCI requirements draft (v0.1), built as a standalone bridge.

SliceTCI was called FlexTCI up to version 0.5.6. On first start, 0.6.0 moves the settings and logs from `%APPDATA%\FlexTCI` to `%APPDATA%\SliceTCI`. FlexTCI's update check does not find SliceTCI releases, so download 0.6.0 by hand once. Then use **Install to Program Files** and delete the old `FlexTCI` desktop shortcut.

![SliceTCI 0.3.0 with WSJT-X 3.0 decoding FT8 on a FLEX-6600M, audio direct from the radio](SliceTCIserver.png)

## Download and install

Download `SliceTCI-<version>.exe` from the [latest release](https://github.com/va3mw/SliceTCI/releases/latest) and run it. It is a single exe with no installer and needs no runtime beyond Windows' WebView2, which current Windows 10 and 11 include. Allow it through Windows Firewall when asked, since radio audio arrives over UDP.

To keep it in one place:

- **Settings > Install to Program Files** copies the running exe to `C:\Program Files\SliceTCI\SliceTCI.exe`, creates a desktop shortcut and restarts from there. Windows shows a UAC prompt for the copy; SliceTCI itself keeps running as a normal user. Settings and logs stay in `%APPDATA%\SliceTCI`. TCI clients reconnect. Up to 0.6.2 Install put the exe in `%APPDATA%\SliceTCI`; after installing to Program Files, that old copy is deleted at the next start.
- **Settings > Desktop shortcut** only adds a shortcut to the exe that is running.
- **Settings > Check for updates** compares the running version with the [latest GitHub release](https://github.com/va3mw/SliceTCI/releases/latest). If a newer one exists it asks, then downloads it to the temp folder, checks it against the SHA-256 GitHub published, swaps it in and restarts. In Program Files the swap needs the same UAC prompt. The previous exe stays as `SliceTCI.exe.old` until the next start (in Program Files, until the next Windows restart).

SliceTCI also checks once at start-up and notes an available update in the log; it never installs without asking. Update checks only work while the repository is public: GitHub answers 404 for a private one, and SliceTCI reports "no public release found".

### Using a second radio

**Settings > Second radio shortcut** puts a `SliceTCI Radio2` shortcut on the desktop. It starts a second copy (`-profile=Radio2`) with its own settings, TCI ports from 50011 and its own WSJT-X shortcuts. Connect each copy to a different radio.

### Running several copies of WSJT-X

Step-by-step guide: [Detailed instructions for multiple WSJT-X copies](multiple-wsjtx.md).

Several copies of WSJT-X can run at the same time by starting each with the `--rig-name` switch, as explained in the WSJT-X user documentation. Each copy must use its own TCI port, one per slice: for example Slice A on `127.0.0.1:50001`, Slice B on `127.0.0.1:50002`, and so on. Add a SliceTCI channel for each slice first.

**Settings > WSJT-X > Desktop shortcuts** does this for you. For each channel it puts a shortcut on the desktop, `WSJT-X A TCI` and so on, that starts `wsjtx.exe --rig-name=SliceA-TCI` (`SliceB-TCI` for Slice B, and so on). SliceTCI finds WSJT-X through its installer entry or in `C:\WSJT\wsjtx\bin`; if it cannot, or you have more than one, it asks. **Find...** changes which `wsjtx.exe` is used. Each copy keeps its own settings in `%LOCALAPPDATA%\WSJT-X - SliceA-TCI`. If a copy has no settings yet, SliceTCI creates them from your main WSJT-X settings (callsign, grid and the rest) and sets them up for TCI: Rig **TCI Client RX1**, TCI Server `127.0.0.1:<the channel's port>`, TCI audio, PTT **CAT**, Mode and Split **None**. A copy that already has settings is left alone; if its TCI Server does not match the channel's port, SliceTCI says so. Add channels first, then click the button again to get shortcuts for the new ones.

![Two WSJT-X copies, one set to TCI Server 127.0.0.1:50001 and the other to 127.0.0.1:50002](networksetup.png)

[This video](https://youtu.be/mfA3jJSVtgU?si=5zD4stqse5kcwa_V) shows the idea. It uses DAX; with SliceTCI, set each copy's audio to **TCI audio** instead.

## How it works

```
WSJT-X ──ws://127.0.0.1:50001──┐                      ┌── TCP 4992 ── radio API (slice A: freq, mode, PTT…)
WSJT-X ──ws://127.0.0.1:50002──┤  SliceTCI (one port  ├── UDP  ◄──── dax_rx stream per channel (VITA-49)
Log4OM ──ws://127.0.0.1:50001──┘   per slice)         └── UDP  ────► dax_tx stream (whoever is keyed)
```

**Audio** comes straight from the radio. SliceTCI registers a UDP port with `client udpport` and opens a `dax_rx` stream for each channel's DAX channel. It opens a `dax_tx` stream for transmit, taking DAX TX ownership with `stream set … tx=1`. RX arrives as float32 stereo at the slice's `sample_rate` (24 kHz on a 6600M) and is resampled to whatever the TCI client asked for. TX goes out in 128-frame packets, by default as int16 mono at 24 kHz, which gives the same RF output as DAX. The **Format** box under TX Audio can send float32 stereo at the TX slice's rate instead, which measured about 3 dB lower (#4). The streams are recreated after a reconnect. Windows Firewall must allow SliceTCI to receive UDP. Each channel has an RX gain (default 0 dB, the same level as the DAX app's RX slider at its default of 50), and there is one TX gain (default −6 dB, the same as DAX TX at 50). The mouse wheel moves either gain slider 1 dB per notch. Up to 0.6.2 the RX default was −40 dB; a channel whose gain was never changed now starts 40 dB louder, so check the level once after updating.

* **One TCI port per slice.** Each channel is a port, a slice letter, a DAX channel and an RX gain. The defaults are Slice A → port 50001 → DAX 1 and Slice B → 50002 → DAX 2. Each WSJT-X or JTDX instance uses **TCI Client RX1** on its own port. A client set to RX2 also works: every receiver index on a port maps to that port's slice.
* You can run as many channels as the radio has slices: 2, 4 or 8 depending on the model (the radio reports it; the default is 1 channel). Several clients can share a port (for example WSJT-X and a logger on the same slice), and they are kept in sync.
* SmartSDR (or another GUI station) must be running, because it owns the slices, unless you turn on [running without SmartSDR](#running-without-smartsdr). SmartSDR DAX is not needed. SliceTCI binds to the station you pick, so in multiFLEX "Slice A" means *that station's* Slice A.
* When a client connects, the slice's DAX channel is set to match its assignment. You can turn this off in Settings (**Set the slice's DAX channel when a client connects**).
* **Band changes.** After a tune to another band, whether from a TCI client or a band button in SmartSDR/Maestro, the radio does not send the slice's new `RF_frequency`; it only reports `transmit freq=` (seen on an AU-520 with v4.3.16). SliceTCI applies that to the TX slice, so clients follow band changes on the transmit slice. A tune from a TCI client that the radio accepts is kept even if the radio does not report it (#7). See the open items for band changes made in SmartSDR on other slices.

### Digital modes over the internet

When the radio is remote (over a VPN, Tailscale or any internet link), expect some packet loss and data corruption in the audio. The DAX streams are UDP, which does not resend lost packets or repair damaged ones, so this is normal behaviour of the protocol and not a SliceTCI fault. On a poor link you may see fewer decodes, weaker reports or failed decodes in WSJT-X, and gaps in the transmitted audio. A wired, low-latency connection gives the best results.

## WSJT-X setup

1. **Settings → Radio:** Rig **TCI Client RX1**, TCI Server `127.0.0.1:50001` (the channel's port). PTT method **CAT**. Mode **None** (SliceTCI switches USB/LSB to DIGU/DIGL itself when transmitting). Split operation **Rig**, **Fake It** or **None** (see [Split](#split)).

   ![WSJT-X Radio settings for SliceTCI](TCI-Rig.png)

2. **Settings → Audio:** tick **Use TCI Audio (restart required)**, set Input and Output to **TCI audio**, then restart WSJT-X. Set the receive level with SliceTCI's **RX dB** for the channel (aim for about 30 dB on the WSJT-X meter) rather than WSJT-X's Rx gain.

   ![WSJT-X Audio settings for SliceTCI](TCI-Audio.png)

**Known WSJT-X issue (seen in WSJT-X improved 3.0.0 and 3.0.2; the same check is in genuine WSJT-X's source):** at start-up WSJT-X may show **Rig Control Error**, with the detail *TCI audio cannot be started as frequency is OOB*. It happens even when the slice is on a normal frequency.

The cause is a timing race inside WSJT-X improved:
- After opening the TCI connection, WSJT-X waits a fixed 2 s, plus 0.5 s for audio, before it passes the radio's frequency to its main window (`Transceiver/TCITransceiver.cpp`). SliceTCI sends the frequency the moment WSJT-X connects, but no TCI message ends that wait early.
- Meanwhile WSJT-X checks its band box on a 5 s start-up timer and again when Monitor turns on (`widgets/mainwindow.cpp`). If no frequency has arrived yet, the band box reads "OOB" and the check fails.
- The first failure triggers a silent retry. The retry does not reconnect, so the second check fails too and shows the dialog.

SliceTCI cannot fix this from the server side. To recover, click **Retry** in the error dialog, or open WSJT-X **Settings** and close it with **OK**. Either way the check runs again once the frequency is known, and WSJT-X works normally.

For the second slice, run another WSJT-X instance (`wsjtx --rig-name=SliceB`) and point it at port 50002.

## Split

A client's `split_enable` uses a second slice as the transmit VFO. SliceTCI takes an existing transmit slice on the same band that no channel is using, or creates one next to the receive slice, so the radio needs a free slice. `vfo:0,1` is the transmit frequency. The transmit flag is never moved while the radio is on the air. Ending split, or the last client leaving, hands transmit back and removes a slice SliceTCI created.

## S-meter, power and SWR

`rx_sensors_enable` and `tx_sensors_enable` (30 to 1000 ms) report the signal level, and while that channel is transmitting, forward power, SWR and mic level from the radio's meters. The mic value is the radio's own dBFS reading.

## CW macros

`cw_macros` and `cw_msg` are sent by the radio's CWX keyer, so the transmit slice must be in CW. `cw_macros_stop`, `cw_macros_speed` and `cw_keyer_speed` (5 to 60 WPM) work, and CW stops if the client disconnects. Not supported: speed changes inside a message, joined prosigns (the letters are sent separately), correcting a queued callsign, `cw_macros_delay`, the CW terminal and the live keyer.

## Running without SmartSDR

Off by default (**Settings > Without SmartSDR**). When it is on and no GUI station is connected, SliceTCI registers as a station named `SliceTCI` and opens a slice for each channel. It is **receive only until you choose a TX antenna**. Power is held to the limit you set (default 10), and SliceTCI does not raise the radio's power, except that a radio reporting 0 for the new station is set to the limit.

## Transmit safety

* Only one TCI client can transmit at a time. A second client trying to key is refused, and the refusal is logged.
* The radio unkeys if the transmitting client **disconnects or crashes**. Dead links are caught by WebSocket ping, with a 10 s read timeout.
* If the client keyed with TCI audio (`TRX:0,true,tci`), the radio also unkeys when the client **stops sending TX audio** for the safety timeout (default 2000 ms). It unkeys too if the **DAX TX stream to the radio stalls**, and that case is logged separately.
* `TX_ENABLE` follows the radio's interlock `tx_allowed` and `transmit inhibit`. Keying is refused while it is false.
* `TRX` reports true only while the bound station's transmitter is keyed (interlock `tx_client_handle`), so another multiFLEX station transmitting does not show up as this client's TX.
* Any TCI client may unkey TCI transmit. Transmit started in SmartSDR (MOX, mic PTT) is never unkeyed by a client's `TRX:false`.
* When a client transmits its own (TCI) audio, a slice left in **USB/LSB is switched to DIGU/DIGL**, and **TX DAX is turned on** if it was off. Without DAX the client's audio never reaches the transmitter. Both changes happen before keying, are logged as warnings, and are left in place. You can turn this off in Settings. SliceTCI then only switches DAX on for the duration of the transmission.

## Security

TCI has no authentication, so SliceTCI limits who can reach it:
* TCI ports listen on loopback only (`127.0.0.1` and `[::1]`), never on the LAN.
* **Web pages are refused.** A browser can open `ws://127.0.0.1:…` from any site you visit, so connections that carry a non-localhost `Origin` header get HTTP 403 and are logged. Native clients send no `Origin` header and are not affected.
* Audio UDP packets are accepted only from the radio's IP address.
* Client input is bounded: audio sample rates must be TCI rates, frames are capped at 1 MB, and logged frames and the ignored-command list have size limits.
* The Go toolchain is pinned in `go.mod` to a release with no known reachable vulnerabilities (`govulncheck ./...`).

## Logging

The log window filters by level (Traffic, Debug, Info, Warnings, Errors) and by text. **Capture TCI/API traffic** records every TCI line in each direction (`#n <-`, `#n ->`) and every radio API command and status. Logs are also written daily to `%APPDATA%\SliceTCI\logs\` (the log window's **Folder** button). Each unkey line carries a TX summary, for example `keyed 12.6 s, 590 TX_CHRONO sent, 590 audio blocks received`.

## TCI coverage

| Area | Commands |
|---|---|
| Init burst | `protocol`, `device`, `receive_only`, `trx_count:2` (both indices map to the port's slice, so RX1 and RX2 client settings work), `channel_count:2`, `vfo_limits`, `if_limits`, `modulations_list`, full state, `start`, `ready` |
| Tuning | `vfo` (B is the TX frequency in split, otherwise it echoes A), `split_enable`, `dds`/`if` (read-only), `modulation`, `rx_filter_band`, `rit_*`, `xit_*` |
| TX | `trx` (incl. `tci` source), `tune`, `drive`, `tune_drive`, `tx_enable` |
| Audio | `audio_start/stop`, `audio_samplerate` 8/12/24/48 kHz, `audio_stream_sample_type`, `audio_stream_channels`, `audio_stream_samples`, `tx_stream_audio_buffering`, TX_CHRONO pull model |
| CW | `cw_macros`, `cw_msg`, `cw_macros_stop`, `cw_macros_speed` (and `_up`/`_down`), `cw_keyer_speed`, `cw_macros_empty` (out), `callsign_send` (out) |
| Sensors | `rx_sensors_enable`, `tx_sensors_enable`, `rx_sensors`, `rx_channel_sensors`, `tx_sensors`, `rx_smeter` |
| Spots | `spot`, `spot_delete`, `spot_clear` (in), `clicked_on_spot` (out) |
| Ignored (logged once) | live CW keyer and terminal, volume/mute, NB/NR/ANF, IQ, line-out, and anything unknown |

Set commands are echoed to every client right away (WSJT-X waits for this). The value is then held until the radio confirms it, which stops stale radio status from making the value bounce.

Spots: `SPOT:callsign,mode,freqHz,ARGB,text;` becomes a panadapter spot (`spot add`, source `SliceTCI`) that the radio expires after 15 minutes. A callsign has one spot, so sending it again moves it. `SPOT_DELETE` and `SPOT_CLEAR` remove only spots that SliceTCI added (`spot remove <index>`, never `spot clear`), so cluster or N1MM spots are left alone. Clicking a TCI spot in SmartSDR sends `clicked_on_spot:callsign,freqHz;` to every TCI client. **Show TCI spots on the panadapter** in Settings turns all of this off.

Modes: `modulations_list` is built from the slice's `mode_list` as reported by the radio. A FLEX-6600M without waveforms gives `lsb,usb,am,cw,digl,digu,sam,nfm,dfm,rtty`. The mapping is Flex FM/NFM↔`nfm` and FDV↔`freedv`. `DEVICE` reports the model from the radio's `info` reply.

Each port listens on both `127.0.0.1` and `[::1]`, so `localhost` works in clients that resolve it to IPv6.

## Build and test

```bash
wails build            # -> build/bin/SliceTCI.exe (no C compiler needed)
go test ./...          # includes end-to-end tests against a fake radio (TCP API + VITA-49 UDP)
```

Both are meant to run on Windows. To build the Windows exe from macOS or Linux, use `wails build -platform windows/amd64 -skipbindings`; skipping bindings is needed because Wails generates them by running the app's Go code on the build machine, and `internal/flex` uses a Windows-only socket option. For the same reason `go test` only compiles on Windows.

Settings are stored in `%APPDATA%\SliceTCI\config.json`. That includes the window's last position, so SliceTCI reopens where it was closed (on any monitor that is still connected; otherwise Windows centres it).

### Releasing

Bump `version` in `main.go` and `productVersion` in `wails.json`, write `RELEASE-NOTES.md`, then push the commit to a `release/<version>` branch. The `release` workflow tests and builds on Windows and creates a GitHub release tagged `v<version>` with the exe attached as `SliceTCI-<version>.exe`. GitHub records the asset's SHA-256, which the updater checks.

## Layout

```
main.go, app.go          Wails app and UI bindings
app_install.go           Install, shortcut and update actions (install.go, update.go, shortcut_windows.go)
frontend/dist/index.html UI (plain HTML/JS, no npm)
internal/flex            radio discovery (UDP 4992) and SmartSDR TCP API client
internal/vita            VITA-49 DAX audio packets (parse/build)
internal/audio           resampler and TX FIFO
internal/tci             TCI text/binary protocol, sample formats, mode map
internal/bridge          channels, clients, direct RX/TX streams, view diffing, TX arbitration and safety
internal/logx, config    logging and persisted settings
tools/mkicon             draws the icon (build/appicon.png, build/windows/icon.ico); own module: go -C tools/mkicon run . ../..
```

## Not done yet / open items

* IQ and SmartLink are deferred, as are other phase 2/3 items in the requirements draft.
* Split, sensors, CW macros and running without SmartSDR are tested against a fake radio only, not yet on real hardware. Try transmit into a dummy load first.
* The TX gain trim is a simple software gain. The level that gives full rated power (OI-15) still has to be measured.
* `PROTOCOL` reports `ExpertSDR3,2.0` by default for client compatibility (OI-23). You can change it in the UI.
* A slice that is **not** the TX slice does not follow a band change made outside SliceTCI, because the radio reports no new frequency for it. Reconnect the client if that happens.
* Tested on a FLEX-6600M (WSJT-X 3.0 and JTDX, each on its own port and slice, with JTDX set as TCI Client RX2) and on an AU-520 with SmartSDR v4.3.16 (WSJT-X improved 3.0.2). MSHV and Log4OM are still to be tested. Use the traffic log to capture sessions.

## License

MIT. See [LICENSE](LICENSE).
