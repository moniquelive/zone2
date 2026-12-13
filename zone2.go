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
	flags.SetOutput(output)

	host := flags.String("host", "", "AVR host/IP")
	mode := flags.String("mode", "toggle", "on|off|toggle|status|main-status|decode-on|decode-off|decode-status")
	timeout := flags.Duration("timeout", 4*time.Second, "Total timeout for status modes; socket timeout for writes")
	verifyAttempts := flags.Int("verify", 20, "Verification attempts after a write")
	verbose := flags.Bool("verbose", false, "Print timings and RX/TX frames to stderr")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(flags.Args(), " "))
	}

	operation := strings.ToLower(strings.TrimSpace(*mode))
	if !validOperation(operation) {
		return fmt.Errorf("mode must be on|off|toggle|status|main-status|decode-on|decode-off|decode-status")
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

	address, err := wsHost(*host)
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
		left := time.Duration(attempts - attempt)
		remaining := end.Sub(now)
		if remaining <= left*backoff {
			return errors.Join(context.DeadlineExceeded, err)
		}
		// Reserve the pauses as well as a share of the budget for later attempts.
		deadline := now.Add((remaining - left*backoff) / (left + 1))
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		conn, resp, dialErr := dialer.DialContext(ctx, u.String(), nil)
		cancel()
		if *verbose {
			log.Printf("mode=%s attempt=%d connect=%s error=%v", operation, attempt, time.Since(now), dialErr)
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
			log.Printf("mode=%s attempt=%d total=%s error=%v", operation, attempt, time.Since(start), err)
		}
		if err == nil {
			_, err = io.WriteString(output, result.String())
			return err
		}
		if left == 0 || !retryable(err, resp) || time.Until(end) <= backoff {
			return err
		}
		time.Sleep(backoff)
	}
}

func retryable(err error, resp *http.Response) bool {
	if errors.Is(err, websocket.ErrBadHandshake) {
		return resp == nil || resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
	}
	var netErr net.Error
	var closeErr *websocket.CloseError
	return errors.As(err, &netErr) || errors.As(err, &closeErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, protocol.ErrInvalidState)
}

func execute(operation string, client avrClient, timeout time.Duration, verifyAttempts int, output io.Writer) error {
	if !validOperation(operation) {
		return fmt.Errorf("unsupported operation: %q", operation)
	}

	switch operation {
	case "main-status":
		state, err := client.QueryMainPower(timeout)
		if err != nil {
			return err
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
	case "on", "off", "toggle", "status", "main-status", "decode-on", "decode-off", "decode-status":
		return true
	default:
		return false
	}
}

func isWriteOperation(operation string) bool {
	switch operation {
	case "on", "off", "toggle", "decode-on", "decode-off":
		return true
	default:
		return false
	}
}

func wsHost(host string) (string, error) {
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
		return net.JoinHostPort(address.String(), "50001"), nil
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		address, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
		if err != nil {
			return "", fmt.Errorf("invalid AVR host: %q", host)
		}
		return net.JoinHostPort(address.String(), "50001"), nil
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

	return net.JoinHostPort(host, "50001"), nil
}
