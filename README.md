# zone2

I was tired of navigating into tiny menus on my receiver console so I created this small Go CLI to control **Zone 2 power** and selected AVR modes on Arcam/AudioControl/JBL Synthesis receivers that expose the setup WebSocket API on port `50001`.

The tool supports:

- `on`
- `off`
- `toggle`
- `status` (prints `on` or `off`)
- `main-status` (prints `on` or `off` for the main zone power)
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

- `zone2` -> Linux ARM64 binary (for Home Assistant OS on Raspberry Pi 5)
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
./zone2-macos-arm64 -host YOUR_AVR_IP -mode main-status
./zone2-macos-arm64 -host YOUR_AVR_IP -mode on
./zone2-macos-arm64 -host YOUR_AVR_IP -mode off
./zone2-macos-arm64 -host YOUR_AVR_IP -mode toggle
./zone2-macos-arm64 -host YOUR_AVR_IP -mode decode-status
./zone2-macos-arm64 -host YOUR_AVR_IP -mode decode-on
./zone2-macos-arm64 -host YOUR_AVR_IP -mode decode-off
```

Flags:

- `-host` (required, e.g. `192.168.1.50`)
- `-mode` (`on|off|toggle|status|main-status|decode-on|decode-off|decode-status`)
- `-timeout` (default: `4s`, total budget for status modes, per socket operation for writes)
- `-verify` (default: `20`, range: `1`–`100`, only used for writes)
- `-verbose` (prints connection and query timings, attempts, errors and raw TX/RX frames to stderr)

`status`, `main-status` and `decode-status` make up to three attempts on transient errors, each on a fresh WebSocket. The timeout includes connection, handshake, requests and pauses (up to 200 ms each). Failed reads return a nonzero exit code without printing a state. No previous result is cached.

`decode-status` checks main power first. Confirmed standby, an explicit no-audio response (`15 21`), or a valid non-stereo input returns `off` without querying the stereo decode mode. Zone 2 is independent of main power. Writes are never replayed after a connection failure, and a `MODE` press must be confirmed before advancing again.

Decode mode commands act on the live stereo `Decode Mode` field. The tool reads the current decode mode, calculates the remaining `MODE` button presses in the AVR's cycle, sends one press at a time, and verifies each state transition before continuing. These commands require the current incoming audio to be stereo.

## Home Assistant OS (native on Raspberry Pi 5)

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

- Receiver must be reachable from HA host on TCP `50001`.
- If commands are intermittent, keep `-timeout 4s` and `-verify 20`.
- `status` output is intentionally plain (`on` or `off`) for easy HA parsing.
