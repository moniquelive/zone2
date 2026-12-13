package protocol

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	cmdMainPower      = 0x00
	cmdRemote         = 0x08
	cmdStereoDecode   = 0x10
	cmdMenu           = 0x14
	cmdIncomingFormat = 0x43
	cmdZone2          = 0x2F

	decodeStereo            = 0x01
	decodeFiveSevenChStereo = 0x09
	remoteMainZone          = 0x10
	remoteDecodeModeNext    = 0x20
	channelConfigStereo     = 0x02
	channelConfigStereoAltA = 0x0E
	channelConfigStereoAltB = 0x0F
	maxMessageSize          = 64 << 10
)

const DecodeStereo = decodeStereo
const DecodeFiveSevenChStereo = decodeFiveSevenChStereo

// MaxVerificationAttempts bounds caller-controlled retry work.
const MaxVerificationAttempts = 100

var ErrInvalidState = errors.New("invalid command in current state (status=0x85)")

var stereoDecodeModeCycle = []byte{
	0x01, // Stereo
	0x09, // 5/7 Ch Stereo
	0x04, // Dolby Surround
	0x0A, // DTS Neural:X
	0x0F, // Auro-Matic 3D
	0x10, // Auro-2D
	0x0E, // Auro Native
}

type Client struct {
	conn        *websocket.Conn
	verbose     bool
	deadline    time.Time
	operationMu sync.Mutex
	sleep       func(time.Duration)
}

func NewClient(conn *websocket.Conn, verbose bool, deadline time.Time) *Client {
	conn.SetReadLimit(maxMessageSize)
	return &Client{conn: conn, verbose: verbose, deadline: deadline, sleep: time.Sleep}
}

func Zone2State(status byte) string {
	if status == 1 {
		return "on"
	}

	return "off"
}

func PowerState(status byte) string {
	switch status {
	case 0:
		return "off"
	case 1:
		return "on"
	default:
		return "unknown"
	}
}

func DecodeModeState(mode byte) string {
	if mode == DecodeFiveSevenChStereo {
		return "on"
	}

	return "off"
}

func StereoDecodeModeName(mode byte) string {
	switch mode {
	case 0x01:
		return "Stereo"
	case 0x04:
		return "Dolby Surround"
	case 0x07:
		return "Neo:6 Cinema"
	case 0x08:
		return "Neo:6 Music"
	case 0x09:
		return "5/7 Ch Stereo"
	case 0x0A:
		return "DTS Neural:X"
	case 0x0B:
		return "Logic 16 Immersion"
	case 0x0C:
		return "DTS Virtual:X"
	case 0x0D:
		return "Dolby Virtual Height"
	case 0x0E:
		return "Auro Native"
	case 0x0F:
		return "Auro-Matic 3D"
	case 0x10:
		return "Auro-2D"
	default:
		return "---"
	}
}

func IsStereoChannelConfig(channel byte) bool {
	return channel == channelConfigStereo || channel == channelConfigStereoAltA || channel == channelConfigStereoAltB
}

func StereoDecodeModePresses(current, target byte) (int, bool) {
	currentIndex := -1
	targetIndex := -1
	for i, mode := range stereoDecodeModeCycle {
		if mode == current {
			currentIndex = i
		}
		if mode == target {
			targetIndex = i
		}
	}

	if currentIndex == -1 || targetIndex == -1 {
		return 0, false
	}

	if targetIndex >= currentIndex {
		return targetIndex - currentIndex, true
	}

	return len(stereoDecodeModeCycle) - currentIndex + targetIndex, true
}

func (c *Client) QueryMenuState(timeout time.Duration) (byte, error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()

	return c.queryByte(cmdMenu, "menu", timeout)
}

func (c *Client) QueryIncomingAudioFormat(timeout time.Duration) (byte, byte, error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()

	payload, err := c.queryPayload(cmdIncomingFormat, "incoming format", 2, timeout)
	if err != nil {
		return 0, 0, err
	}

	return payload[0], payload[1], nil
}

func (c *Client) QueryMainPower(timeout time.Duration) (byte, error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()

	return c.queryByte(cmdMainPower, "main power", timeout)
}

func (c *Client) QueryStereoDecodeMode(timeout time.Duration) (byte, error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()

	return c.queryByte(cmdStereoDecode, "stereo decode", timeout)
}

func (c *Client) queryByte(command byte, operation string, timeout time.Duration) (byte, error) {
	payload, err := c.queryPayload(command, operation, 1, timeout)
	if err != nil {
		return 0, err
	}

	return payload[0], nil
}

func (c *Client) queryPayload(command byte, operation string, length int, timeout time.Duration) (payload []byte, err error) {
	if err := validateTimeout(timeout); err != nil {
		return nil, err
	}
	start := time.Now()
	if c.verbose {
		defer func() {
			log.Printf("query=%q command=0x%02X elapsed=%s error=%v", operation, command, time.Since(start), err)
		}()
	}
	if err := c.sendCommand(command, []byte{0xF0}, timeout); err != nil {
		return nil, err
	}

	deadline := start.Add(timeout)
	var invalid error
	for {
		messages, err := c.readMessagesForCommand(command, deadline)
		if err != nil {
			return nil, errors.Join(invalid, err)
		}
		var rejected error
		for _, msg := range messages {
			status, data, err := parseResponse(msg, command)
			if command == cmdMainPower {
				if err != nil {
					return nil, err
				}
				return mainPowerPayload(status, data)
			}
			switch {
			case err != nil:
				invalid = err
			case status != 0:
				rejected = queryError(operation, status)
			case len(data) < length:
				invalid = fmt.Errorf("%s payload too short: %d", operation, len(data))
			case len(data) != length || !validPayload(command, data):
				invalid = fmt.Errorf("invalid %s payload: % X", operation, data)
			default:
				return data, nil
			}
		}
		if rejected != nil {
			return nil, rejected
		}
		// An incomplete or unrelated notification may precede the actual reply.
	}
}

func mainPowerPayload(status byte, data []byte) ([]byte, error) {
	if status != 0 {
		return nil, queryError("main power", status)
	}
	if len(data) != 1 || data[0] > 1 {
		return nil, fmt.Errorf("invalid main power payload: % X", data)
	}
	return data, nil
}

func queryError(operation string, status byte) error {
	if status == 0x85 {
		return fmt.Errorf("%s query: %w", operation, ErrInvalidState)
	}
	return fmt.Errorf("%s query failed: status=0x%02X", operation, status)
}

func validPayload(command byte, data []byte) bool {
	switch command {
	case cmdZone2:
		return data[1] <= 1
	case cmdStereoDecode:
		return data[0] >= 0x01 && data[0] <= 0x10
	case cmdIncomingFormat:
		format, channels := data[0], data[1]
		// SH289E 0x43: the XR-6 reports both fields as undetected when idle.
		if format == 0x15 && channels == 0x21 {
			return true
		}
		return (format <= 0x10 || format == 0x13 || format >= 0x16 && format <= 0x19) &&
			(channels <= 0x1F || channels >= 0x30 && channels <= 0x38)
	}
	return true
}

func (c *Client) QueryZone2Model(timeout time.Duration) ([6]byte, error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()

	return c.queryZone2Model(timeout)
}

func (c *Client) queryZone2Model(timeout time.Duration) ([6]byte, error) {
	var model [6]byte
	payload, err := c.queryPayload(cmdZone2, "zone2", len(model), timeout)
	copy(model[:], payload)
	return model, err
}

func (c *Client) SetZone2Status(current [6]byte, target byte, timeout time.Duration, verifyAttempts int) ([6]byte, error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()

	if target != 0 && target != 1 {
		return current, fmt.Errorf("invalid zone2 power target: 0x%02X", target)
	}
	if err := validateTimeout(timeout); err != nil {
		return current, err
	}
	verifyAttempts, err := normalizeVerificationAttempts(verifyAttempts)
	if err != nil {
		return current, err
	}

	if current[1] == target {
		return current, nil
	}

	desired := current
	desired[1] = target

	if err := c.sendCommand(cmdZone2, desired[:], timeout); err != nil {
		return current, err
	}

	last := current
	for attempt := 0; attempt < verifyAttempts; attempt++ {
		c.sleep(250 * time.Millisecond)

		var updated [6]byte
		var err error
		if attempt == 0 {
			updated, err = c.queryZone2ModelAfterWrite(timeout)
		} else {
			updated, err = c.queryZone2Model(timeout)
		}
		if err != nil {
			return last, fmt.Errorf("verify zone2 write: %w", err)
		}

		last = updated
		if updated[1] == target {
			return updated, nil
		}
	}

	return last, fmt.Errorf("zone2 write did not stick (expected=%s got=%s)", Zone2State(target), Zone2State(last[1]))
}

func (c *Client) queryZone2ModelAfterWrite(timeout time.Duration) ([6]byte, error) {
	var model [6]byte
	if err := c.sendCommand(cmdZone2, []byte{0xF0}, timeout); err != nil {
		return model, err
	}

	var lastParseError error
	deadline := time.Now().Add(timeout)
	for batch := 0; batch < 2; batch++ {
		messages, err := c.readMessagesForCommand(cmdZone2, deadline)
		if err != nil {
			return model, err
		}

		for _, msg := range messages {
			status, payload, err := parseResponse(msg, cmdZone2)
			if err != nil {
				lastParseError = err
				continue
			}
			if status == 0x85 {
				c.sleep(300 * time.Millisecond)
				return c.queryZone2Model(timeout)
			}
			if status != 0x00 {
				return model, fmt.Errorf("zone2 write failed: status=0x%02X", status)
			}
			if len(payload) == len(model) && validPayload(cmdZone2, payload) {
				copy(model[:], payload)
				return model, nil
			}
		}

		// Some receivers acknowledge a write with an empty success payload,
		// while others omit the acknowledgement. A query is already in flight,
		// so consume at most two response batches without introducing a timeout that
		// would make the WebSocket unusable for verification.
	}

	if lastParseError != nil {
		return model, lastParseError
	}
	return model, errors.New("zone2 payload too short after write")
}

func (c *Client) SetStereoDecodeMode(current byte, target byte, timeout time.Duration, verifyAttempts int) (byte, error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()

	if !isStereoDecodeMode(target) {
		return current, fmt.Errorf("invalid stereo decode target: 0x%02X", target)
	}
	if err := validateTimeout(timeout); err != nil {
		return current, err
	}
	verifyAttempts, err := normalizeVerificationAttempts(verifyAttempts)
	if err != nil {
		return current, err
	}

	if current == target {
		return current, nil
	}

	last := current
	for range stereoDecodeModeCycle {
		presses, ok := StereoDecodeModePresses(last, target)
		if !ok {
			return last, fmt.Errorf("cannot calculate decode mode cycle from %s to %s", StereoDecodeModeName(last), StereoDecodeModeName(target))
		}

		if presses == 0 {
			return last, nil
		}

		updated, err := c.advanceStereoDecodeMode(last, timeout, verifyAttempts)
		if err != nil {
			return last, err
		}

		last = updated
	}

	return last, fmt.Errorf("decode mode did not reach %s (got %s)", StereoDecodeModeName(target), StereoDecodeModeName(last))
}

func (c *Client) advanceStereoDecodeMode(current byte, timeout time.Duration, attempts int) (byte, error) {
	last := current

	if err := c.sendCommand(cmdRemote, []byte{remoteMainZone, remoteDecodeModeNext}, timeout); err != nil {
		return last, err
	}

	// MODE is relative: only repeat the read, never an unconfirmed press.
	for range max(4, attempts) {
		c.sleep(500 * time.Millisecond)
		updated, err := c.queryByte(cmdStereoDecode, "stereo decode", timeout)
		if err != nil {
			return last, fmt.Errorf("verify decode mode advance: %w", err)
		}

		last = updated
		if updated != current {
			return updated, nil
		}
	}

	return last, fmt.Errorf("decode mode did not advance from %s", StereoDecodeModeName(current))
}

func isStereoDecodeMode(mode byte) bool {
	for _, candidate := range stereoDecodeModeCycle {
		if mode == candidate {
			return true
		}
	}

	return false
}

func validateTimeout(timeout time.Duration) error {
	if timeout <= 0 {
		return fmt.Errorf("timeout must be positive: %s", timeout)
	}

	return nil
}

func normalizeVerificationAttempts(attempts int) (int, error) {
	if attempts < 1 {
		return 1, nil
	}
	if attempts > MaxVerificationAttempts {
		return 0, fmt.Errorf("verification attempts must not exceed %d: %d", MaxVerificationAttempts, attempts)
	}

	return attempts, nil
}

func (c *Client) limit(deadline time.Time) time.Time {
	if !c.deadline.IsZero() && c.deadline.Before(deadline) {
		return c.deadline
	}
	return deadline
}

func (c *Client) sendCommand(command byte, data []byte, timeout time.Duration) error {
	if err := c.conn.SetWriteDeadline(c.limit(time.Now().Add(timeout))); err != nil {
		return err
	}
	packet := commandPacket(command, data)
	if c.verbose {
		log.Printf("TX: % X", packet)
	}
	return c.conn.WriteMessage(websocket.BinaryMessage, packet)
}

func commandPacket(command byte, data []byte) []byte {
	packet := make([]byte, 0, 5+len(data))
	packet = append(packet, 0x21, 0x01, command, byte(len(data)))
	packet = append(packet, data...)
	return append(packet, 0x0D)
}

func (c *Client) readMessagesForCommand(command byte, deadline time.Time) ([][]byte, error) {
	deadline = c.limit(deadline)
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	for batch := 0; ; batch++ {
		if command == cmdMainPower && batch == 16 {
			return nil, errors.New("too many unrelated WebSocket messages waiting for main power")
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("timed out waiting for command 0x%02X: %w", command, os.ErrDeadlineExceeded)
		}
		messageType, msg, err := c.conn.ReadMessage()
		if err != nil {
			if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
				return nil, fmt.Errorf("timed out waiting for command 0x%02X: %w", command, err)
			}

			return nil, err
		}

		if messageType != websocket.BinaryMessage {
			continue
		}

		if c.verbose {
			log.Printf("RX: % X", msg)
		}

		frames := splitFrames(msg)
		if len(frames) == 0 {
			if len(msg) >= 3 && msg[2] == command {
				return [][]byte{msg}, nil
			}

			continue
		}

		matching := make([][]byte, 0, len(frames))
		consumed := 0
		for _, frame := range frames {
			consumed += len(frame)
			if command == cmdMainPower && frame[1] == 2 {
				continue
			}
			if len(frame) >= 3 && frame[2] == command {
				matching = append(matching, frame)
			}
		}
		if len(matching) > 0 {
			// Do not accept a power state recovered from inside a corrupt frame.
			if command == cmdMainPower && consumed != len(msg) {
				return nil, errors.New("invalid framing around main power response")
			}
			return matching, nil
		}
	}
}

func splitFrames(msg []byte) [][]byte {
	var frames [][]byte

	for i := 0; i < len(msg); {
		if msg[i] != 0x21 {
			i++
			continue
		}

		if i+5 >= len(msg) {
			break
		}

		frameLen := int(msg[i+4]) + 6
		if i+frameLen > len(msg) {
			// The marker may be junk or the start of a truncated frame. Keep
			// scanning so a later complete frame in the same message is not lost.
			i++
			continue
		}

		frame := msg[i : i+frameLen]
		if frame[len(frame)-1] != 0x0D {
			i++
			continue
		}

		frames = append(frames, frame)
		i += frameLen
	}

	return frames
}

func parseResponse(msg []byte, expectedCommand byte) (byte, []byte, error) {
	if len(msg) < 6 {
		return 0, nil, fmt.Errorf("response too short: %d", len(msg))
	}

	if msg[0] != 0x21 || msg[1] != 0x01 {
		return 0, nil, fmt.Errorf("bad framing: % X", msg)
	}

	if msg[2] != expectedCommand {
		return 0, nil, fmt.Errorf("unexpected command 0x%02X", msg[2])
	}

	if msg[len(msg)-1] != 0x0D {
		return 0, nil, fmt.Errorf("missing terminator")
	}

	status := msg[3]
	declaredLen := int(msg[4])
	if declaredLen+6 != len(msg) {
		return 0, nil, fmt.Errorf("length mismatch: declared=%d actual=%d", declaredLen, len(msg))
	}

	payload := msg[5 : len(msg)-1]
	return status, payload, nil
}
