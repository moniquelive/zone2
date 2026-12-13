package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gorilla/websocket"

	"github.com/moniquelive/zone2/internal/protocol"
)

type websocketDialer interface {
	DialContext(context.Context, string, http.Header) (*websocket.Conn, *http.Response, error)
}

const modes = "on|off|toggle|status|main-status|main-on|main-off|decode-on|decode-off|decode-status"

type avrClient interface {
	QueryMainPower(time.Duration) (byte, error)
	QueryIncomingAudioFormat(time.Duration) (byte, byte, error)
	QueryStereoDecodeMode(time.Duration) (byte, error)
	SetStereoDecodeMode(byte, byte, time.Duration, int) (byte, error)
	QueryZone2Model(time.Duration) ([6]byte, error)
	SetZone2Status([6]byte, byte, time.Duration, int) ([6]byte, error)
}

func main() {
	if err := run(os.Args[1:], os.Stdout, websocket.DefaultDialer); err != nil {
		log.Fatal(err)
	}
}

func run(args []string, output io.Writer, dialer websocketDialer) error {
	flags := flag.NewFlagSet("zone2", flag.ContinueOnError)
	var usage strings.Builder
	flags.SetOutput(&usage)

	host := flags.String("host", "", "AVR host/IP")
	mode := flags.String("mode", "toggle", modes+" (on/off/toggle control Zone 2; main-on/main-off control Zone 1)")
	timeout := flags.Duration("timeout", 4*time.Second, "Total status timeout; socket timeout for writes (main power capped at 22s total)")
	verifyAttempts := flags.Int("verify", 20, "Verification attempts after a write (1-100)")
	verbose := flags.Bool("verbose", false, "Print timings and RX/TX frames to stderr")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = io.WriteString(output, usage.String())
			return err
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(flags.Args(), " "))
	}

	operation := strings.ToLower(strings.TrimSpace(*mode))
	if !validOperation(operation) {
		return fmt.Errorf("mode must be %s", modes)
	}
	if *timeout <= 0 {
		return fmt.Errorf("timeout must be positive: %s", *timeout)
	}
	if isWriteOperation(operation) {
		if *verifyAttempts < 1 {
			return fmt.Errorf("verify attempts must be at least 1: %d", *verifyAttempts)
		}
		if *verifyAttempts > protocol.MaxVerificationAttempts {
			return fmt.Errorf("verify attempts must not exceed %d: %d", protocol.MaxVerificationAttempts, *verifyAttempts)
		}
	}

	if operation == "main-on" || operation == "main-off" {
		address, err := receiverAddress(*host, "50000")
		if err != nil {
			return err
		}
		target := byte(0)
		if operation == "main-on" {
			target = 1
		}
		if err := protocol.SetMainPower(address, target, *timeout, *verifyAttempts, *verbose); err != nil {
			return err
		}
		_, err = fmt.Fprintln(output, protocol.PowerState(target))
		return err
	}

	address, err := receiverAddress(*host, "50001")
	if err != nil {
		return err
	}
	u := url.URL{Scheme: "ws", Host: address, Path: "/"}
	backoff := min(200*time.Millisecond, *timeout/10)
	attempts := 1
	readOnly := !isWriteOperation(operation)
	if readOnly {
		attempts = 3
	}
	start := time.Now()
	end := start.Add(*timeout)
	for attempt := 1; ; attempt++ {
		now := time.Now()
		left := attempts - attempt
		deadline := protocol.AttemptDeadline(now, end, left, backoff)
		if !deadline.After(now) {
			return errors.Join(context.DeadlineExceeded, err)
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		conn, resp, dialErr := dialer.DialContext(ctx, u.String(), nil)
		cancel()
		if *verbose {
			log.Printf("mode=%s protocol=ws attempt=%d connect=%s remaining=%s error=%v", operation, attempt, time.Since(now), time.Until(deadline), dialErr)
		}
		var result strings.Builder
		err = dialErr
		if err == nil {
			if !readOnly {
				deadline = time.Time{}
			}
			client := protocol.NewClient(conn, *verbose, deadline)
			err = execute(operation, client, *timeout, *verifyAttempts, &result)
			conn.Close()
		} else if resp != nil {
			err = fmt.Errorf("WebSocket handshake HTTP %d: %w", resp.StatusCode, err)
		}
		if *verbose {
			log.Printf("mode=%s protocol=ws attempt=%d total=%s remaining=%s error=%v", operation, attempt, time.Since(start), max(0, time.Until(end)), err)
		}
		if err == nil {
			_, err = io.WriteString(output, result.String())
			return err
		}
		if left == 0 || !retryable(err, resp) || time.Until(end) <= backoff {
			return err
		}
		if *verbose {
			log.Printf("mode=%s protocol=ws retry_in=%s reason=%v", operation, backoff, err)
		}
		time.Sleep(backoff)
	}
}

func retryable(err error, resp *http.Response) bool {
	if errors.Is(err, websocket.ErrBadHandshake) {
		return resp == nil || resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout
	}
	return protocol.Transient(err)
}

func execute(operation string, client avrClient, timeout time.Duration, verifyAttempts int, output io.Writer) error {
	switch operation {
	case "main-status":
		state, err := client.QueryMainPower(timeout)
		if err != nil {
			return err
		}
		if state > 1 {
			return fmt.Errorf("invalid main power: 0x%02X", state)
		}
		_, err = fmt.Fprintln(output, protocol.PowerState(state))
		return err
	case "decode-status":
		state, err := queryDecodeSwitchState(client, timeout)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(output, state)
		return err
	case "decode-on", "decode-off":
		if err := ensureStereoInput(client, timeout); err != nil {
			return err
		}

		current, err := client.QueryStereoDecodeMode(timeout)
		if err != nil {
			return err
		}

		target := byte(protocol.DecodeFiveSevenChStereo)
		if operation == "decode-off" {
			target = protocol.DecodeStereo
		}

		updated, err := client.SetStereoDecodeMode(current, target, timeout, verifyAttempts)
		if err != nil {
			return err
		}

		_, err = fmt.Fprintln(output, protocol.DecodeModeState(updated))
		return err
	case "status", "on", "off", "toggle":
		// Only Zone 2 operations may reach the model update below.
	default:
		return fmt.Errorf("unsupported operation: %q", operation)
	}

	model, err := client.QueryZone2Model(timeout)
	if err != nil {
		return err
	}

	if operation == "status" {
		_, err = fmt.Fprintln(output, protocol.Zone2State(model[1]))
		return err
	}

	var target byte
	switch operation {
	case "on":
		target = 1
	case "off":
		target = 0
	case "toggle":
		if model[1] == 0 {
			target = 1
		}
	}

	updated, err := client.SetZone2Status(model, target, timeout, verifyAttempts)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintln(output, protocol.Zone2State(updated[1]))
	return err
}

func queryDecodeSwitchState(client avrClient, timeout time.Duration) (string, error) {
	power, err := client.QueryMainPower(timeout)
	if err != nil {
		return "", err
	}
	if power == 0 {
		return "off", nil
	}
	if power != 1 {
		return "", fmt.Errorf("invalid main power: 0x%02X", power)
	}

	_, channels, err := client.QueryIncomingAudioFormat(timeout)
	if err != nil {
		return "", err
	}

	if !protocol.IsStereoChannelConfig(channels) {
		return "off", nil
	}

	mode, err := client.QueryStereoDecodeMode(timeout)
	if err != nil {
		return "", err
	}
	return protocol.DecodeModeState(mode), nil
}

func ensureStereoInput(client avrClient, timeout time.Duration) error {
	_, channels, err := client.QueryIncomingAudioFormat(timeout)
	if err != nil {
		return err
	}

	if !protocol.IsStereoChannelConfig(channels) {
		return fmt.Errorf("current incoming audio is not stereo; receiver displays multi-channel decode mode instead")
	}

	return nil
}

func validOperation(operation string) bool {
	switch operation {
	case "on", "off", "toggle", "status", "main-status", "main-on", "main-off", "decode-on", "decode-off", "decode-status":
		return true
	default:
		return false
	}
}

func isWriteOperation(operation string) bool {
	switch operation {
	case "on", "off", "toggle", "main-on", "main-off", "decode-on", "decode-off":
		return true
	default:
		return false
	}
}

func receiverAddress(host, defaultPort string) (string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("-host is required (AVR host/IP)")
	}
	if strings.ContainsAny(host, "/?#@") {
		return "", fmt.Errorf("invalid AVR host: %q", host)
	}
	if strings.ContainsFunc(host, unicode.IsSpace) {
		return "", fmt.Errorf("invalid AVR host: %q", host)
	}

	if address, err := netip.ParseAddr(host); err == nil {
		return net.JoinHostPort(address.String(), defaultPort), nil
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		address, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
		if err != nil {
			return "", fmt.Errorf("invalid AVR host: %q", host)
		}
		return net.JoinHostPort(address.String(), defaultPort), nil
	}

	if name, port, err := net.SplitHostPort(host); err == nil {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(port) == "" {
			return "", fmt.Errorf("invalid AVR host and port: %q", host)
		}
		portNumber, err := strconv.ParseUint(port, 10, 16)
		if err != nil || portNumber == 0 {
			return "", fmt.Errorf("invalid AVR port: %q", port)
		}
		return host, nil
	}
	if strings.ContainsAny(host, ":[]") {
		return "", fmt.Errorf("invalid AVR host and port: %q", host)
	}

	return net.JoinHostPort(host, defaultPort), nil
}
