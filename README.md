# zone2

Go CLI for Zone 2, main power and stereo decoding. Status, Zone 2 and decode use the setup WebSocket API on port `50001` on compatible Arcam/AudioControl/JBL Synthesis receivers. Main power **writes** use the AudioControl Concert XR-6's binary TCP protocol on port `50000`.

The tool supports:

- `on`, `off`, `toggle` (Zone 2 only; default: `toggle`)
- `status` (prints `on` or `off` for Zone 2)
- `main-status` (prints `on` or `off` for the main zone power)
- `main-on`, `main-off` (request main zone power on or standby and confirm the result)
- `decode-on` (sets stereo Decode Mode to `5/7 Ch Stereo`)
- `decode-off` (sets stereo Decode Mode to `Stereo`)
- `decode-status` (prints `on` when stereo Decode Mode is `5/7 Ch Stereo`, otherwise `off`)

## Build

Install the pinned Go version and build all supported binaries with mise:

```bash
mise install
mise run build
```

It generates:

- `zone2` -> Linux ARM64 binary, CGO disabled (Home Assistant OS on Raspberry Pi 4/5)
- `zone2-macos-arm64` -> local Apple Silicon test binary
- `zone2-macos-amd64` -> local Intel macOS test binary

To generate release-style artifacts in `dist/`:

```bash
mise run dist
```

To clean generated binaries:

```bash
mise run clean
```

Other development tasks:

```bash
mise run format
mise run format-check
mise run test
mise run vet
mise run ci
```

## Local usage

Examples:

```bash
./zone2-macos-arm64 -host YOUR_AVR_IP -mode status
./zone2-macos-arm64 -host YOUR_AVR_IP -mode main-status -timeout 4s
./zone2-macos-arm64 -host YOUR_AVR_IP -mode main-on -timeout 4s -verify 20
./zone2-macos-arm64 -host YOUR_AVR_IP -mode main-off -timeout 4s -verify 20
./zone2-macos-arm64 -host YOUR_AVR_IP -mode on
./zone2-macos-arm64 -host YOUR_AVR_IP -mode off
./zone2-macos-arm64 -host YOUR_AVR_IP -mode toggle
./zone2-macos-arm64 -host YOUR_AVR_IP -mode decode-status
./zone2-macos-arm64 -host YOUR_AVR_IP -mode decode-on
./zone2-macos-arm64 -host YOUR_AVR_IP -mode decode-off
```

Flags:

- `-host` (required, e.g. `192.168.1.50`; omit the port to select it by mode)
- `-mode` (`on|off|toggle|status|main-status|main-on|main-off|decode-on|decode-off|decode-status`)
- `-timeout` (default: `4s`, total for status modes, per socket operation for Zone 2 and decode writes; see main power limits below)
- `-verify` (default: `20`, range: `1`–`100`, only used for writes)
- `-verbose` (prints connection and query timings, attempts, errors and raw TX/RX frames to stderr)

`status`, `main-status` and `decode-status` make up to three attempts on transient errors, each on a fresh WebSocket. The timeout includes connection, handshake, requests and pauses (up to 200 ms each). Failed reads return a nonzero exit code without printing a state. No previous result is cached.

`decode-status` checks main power first. Confirmed standby, an explicit no-audio response (`15 21`), or a valid non-stereo input returns `off` without querying the stereo decode mode. Zone 2 is independent of main power. Writes are never replayed after a connection failure, and a `MODE` press must be confirmed before advancing again.

Decode mode commands act on the live stereo `Decode Mode` field. The tool reads the current decode mode, calculates the remaining `MODE` button presses in the AVR's cycle, sends one press at a time, and verifies each state transition before continuing. These commands require the current incoming audio to be stereo.

### Main power on the XR-6

```bash
./zone2 -host AVR_IP -mode main-status -timeout 4s
./zone2 -host AVR_IP -mode main-on -timeout 4s -verify 20
./zone2 -host AVR_IP -mode main-off -timeout 4s -verify 20
```

`main-status` uses the same WebSocket read as `decode-status`. Only a successful Zone 1 reply to `0x00` with answer code `00` and exactly one state byte (`00` standby or `01` on) is accepted. Success prints exactly `on` or `off` plus a newline and exits 0. Failures exit nonzero with a diagnostic on stderr and empty stdout. `-verbose` adds timings, deadlines, retries and verification results on stderr.

Three separate 4-second reads plus connection time and pauses could exceed an 8-second wrapper limit. Sharing the 4-second budget avoids this without assuming TCP caused the failures. There is no cross-protocol fallback. Routine polling uses no extra TCP connection on port `50000`, which the native HA integration may already use.

`main-on` and `main-off` use short-lived TCP connections for the whole change:

1. Query actual power (`21 01 00 01 F0 0D`). Up to three attempts share `min(-timeout, 4s)`. Unknown state stops the operation. If already at the target, return success without sending IR.
2. Send the known XR-6 power toggle (`21 01 08 02 10 0C 0D`) **once**, with at most `min(-timeout, 4s)` for connection and write. The [Concert XR manual](https://archive.audiocontrol.com/downloads/home/current/concert-xr-series/concert-xr-series-user-manual.pdf) describes RC-5 simulation via `0x08`; discrete on/off codes for firmware 1.61 were not verified.
3. Wait 250 ms before each fresh query, up to `-verify` times. Each query has at most `min(-timeout, 1s)` including connection. A transient failure consumes one check. Even after a partial write or timeout, only reads are retried. Success requires the actual requested state, not an acknowledgement.

The whole operation has a 22-second ceiling including pauses. A failed verification means the result is uncertain. Read the state again before requesting another change. The shared lock serializes CLI calls, but the physical remote and other controllers can still change the state between a read and a toggle. Standby does not imply that Zone 2 is off.

## Home Assistant OS (native on Raspberry Pi 4/5)

### Existing `zone2-ha` wrapper

The wrapper is maintained outside this repository. For the existing installation, keep the shared `flock` and add `main-on|main-off` to the allowed modes and the **Zone 2 write timeout branch**. Route all three `main-*` modes to `zone2` with `-host "$AVR_IP" -mode "$mode" -timeout 4s` and `-verify 20` for writes. Keep `main-status` in the read branch. Do not retry the entire write in the wrapper.

| Wrapper case pattern | Executable timeout | Total including lock |
| --- | ---: | ---: |
| `main-status\|status\|decode-status` | 8 s | 12 s |
| `main-on\|main-off\|on\|off\|toggle` | 25 s | 27 s |
| `decode-on\|decode-off` | 85 s | 87 s |

Map failed status reads to `unavailable` in the wrapper. Keep `command_timeout: 30` for main power, the existing longer decode limits, and the staggered schedule (main `00/15/30/45`, Zone 2 `07/37`, stereo `22/52`).

```yaml
# Main power command_line switch fields for the existing scheduler
command_on: "/config/bin/zone2-ha -host YOUR_AVR_IP -mode main-on -timeout 4s -verify 20"
command_off: "/config/bin/zone2-ha -host YOUR_AVR_IP -mode main-off -timeout 4s -verify 20"
command_state: "/config/bin/zone2-ha -host YOUR_AVR_IP -mode main-status -timeout 4s"
command_timeout: 30
availability: "{{ value | trim in ['on', 'off'] }}"
value_template: "{{ value | trim == 'on' }}"
```

### Standalone installation example (without the shared wrapper)

### 1) Build the HA binary

On your dev machine:

```bash
mise run build
```

This creates `zone2` (Linux ARM64).

### 2) Copy binary to HA config storage

On Home Assistant, create a bin folder:

```bash
mkdir -p /config/bin
```

Copy `zone2` to `/config/bin/zone2` (for example via Samba share or SSH/SCP).

Make it executable:

```bash
chmod +x /config/bin/zone2
```

### 3) Quick manual test from HA terminal

```bash
/config/bin/zone2 -host YOUR_AVR_IP -mode status -timeout 4s
/config/bin/zone2 -host YOUR_AVR_IP -mode main-status -timeout 4s
/config/bin/zone2 -host YOUR_AVR_IP -mode on -timeout 4s -verify 20
/config/bin/zone2 -host YOUR_AVR_IP -mode off -timeout 4s -verify 20
/config/bin/zone2 -host YOUR_AVR_IP -mode decode-status -timeout 4s
/config/bin/zone2 -host YOUR_AVR_IP -mode decode-on -timeout 4s -verify 20
/config/bin/zone2 -host YOUR_AVR_IP -mode decode-off -timeout 4s -verify 20
```

### 4) Add a switch entity in `configuration.yaml`

```yaml
command_line:
  - switch:
      name: AVR Zone 2
      unique_id: avr_zone2
      command_on: "/config/bin/zone2 -host YOUR_AVR_IP -mode on -timeout 4s -verify 20"
      command_off: "/config/bin/zone2 -host YOUR_AVR_IP -mode off -timeout 4s -verify 20"
      command_state: "/config/bin/zone2 -host YOUR_AVR_IP -mode status -timeout 4s"
      availability: "{{ value | trim | lower in ['on', 'off'] }}"
      value_template: "{{ value | trim | lower == 'on' }}"
      scan_interval: 10
  - switch:
      name: AVR 5/7 Ch Stereo
      unique_id: avr_5_7_ch_stereo
      command_on: "/config/bin/zone2 -host YOUR_AVR_IP -mode decode-on -timeout 4s -verify 20"
      command_off: "/config/bin/zone2 -host YOUR_AVR_IP -mode decode-off -timeout 4s -verify 20"
      command_state: "/config/bin/zone2 -host YOUR_AVR_IP -mode decode-status -timeout 4s"
      availability: "{{ value | trim | lower in ['on', 'off'] }}"
      value_template: "{{ value | trim | lower == 'on' }}"
      scan_interval: 10
```

### 5) Validate and restart Home Assistant Core

```bash
ha core check
ha core restart
```

After restart, add `switch.avr_zone_2` to your dashboard.

## Notes

- Receiver must be reachable from HA on `50001` and, for main power writes, `50000`.
- If commands are intermittent, keep `-timeout 4s` and `-verify 20`.
- `status` output is intentionally plain (`on` or `off`) for easy HA parsing.
