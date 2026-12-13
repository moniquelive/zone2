package protocol

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"time"

	"github.com/gorilla/websocket"
)

// AttemptDeadline reserves time for both the remaining reads and their pauses.
func AttemptDeadline(now, end time.Time, retries int, pause time.Duration) time.Time {
	left := time.Duration(retries)
	return now.Add((end.Sub(now) - left*pause) / (left + 1))
}

func Transient(err error) bool {
	if dns, ok := errors.AsType[*net.DNSError](err); ok && dns.IsNotFound {
		return false
	}
	if closeErr, ok := errors.AsType[*websocket.CloseError](err); ok {
		switch closeErr.Code {
		case websocket.CloseProtocolError, websocket.CloseUnsupportedData, websocket.ClosePolicyViolation,
			websocket.CloseInvalidFramePayloadData, websocket.CloseMessageTooBig:
			return false
		}
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, ErrInvalidState)
}

// Leave three seconds of headroom under the HA wrapper's 25-second limit.
const mainPowerBudget = 22 * time.Second

type powerClient struct {
	address string
	mode    string
	verbose bool
	dial    func(address string, deadline time.Time) (net.Conn, error)
}

func SetMainPower(address string, target byte, timeout time.Duration, verify int, verbose bool) error {
	if target > 1 {
		return fmt.Errorf("invalid main power target: 0x%02X", target)
	}
	if err := validateTimeout(timeout); err != nil {
		return err
	}
	if verify < 1 || verify > MaxVerificationAttempts {
		return fmt.Errorf("verification attempts must be between 1 and %d", MaxVerificationAttempts)
	}
	c := powerClient{
		address: address, mode: "main-" + PowerState(target), verbose: verbose,
		dial: func(address string, deadline time.Time) (net.Conn, error) {
			return (&net.Dialer{Deadline: deadline}).Dial("tcp", address)
		},
	}
	return c.set(target, timeout, verify, time.Now().Add(mainPowerBudget))
}

func (c powerClient) set(target byte, timeout time.Duration, verify int, end time.Time) error {
	// Never spend the whole operation budget before the physical transition.
	initialEnd := time.Now().Add(min(timeout, 4*time.Second))
	if end.Before(initialEnd) {
		initialEnd = end
	}
	pause := min(200*time.Millisecond, timeout/10)
	for attempt := 1; ; attempt++ {
		deadline := AttemptDeadline(time.Now(), initialEnd, 3-attempt, pause)
		state, err := c.query("initial", attempt, deadline)
		if err == nil {
			if state == target {
				return nil
			}
			break
		}
		if attempt == 3 || !Transient(err) || time.Until(initialEnd) <= pause {
			return fmt.Errorf("cannot determine initial main power: %w", err)
		}
		if c.verbose {
			log.Printf("mode=%s protocol=tcp retry_in=%s reason=%v", c.mode, pause, err)
		}
		time.Sleep(pause)
	}

	const settle = 250 * time.Millisecond
	if time.Until(end) <= settle {
		return context.DeadlineExceeded
	}
	conn, err := c.connect("toggle", 1, time.Now().Add(min(timeout, 4*time.Second, time.Until(end)-settle)))
	if err != nil {
		return fmt.Errorf("connect for main power toggle: %w", err)
	}
	// Delivery can be uncertain even on a write error. Only a fresh read can
	// confirm the transition; never send a second IR press.
	writeErr := c.send(conn, cmdRemote, []byte{remoteMainZone, 0x0C})
	conn.Close()
	if writeErr != nil {
		writeErr = fmt.Errorf("main power toggle delivery uncertain: %w", writeErr)
		if c.verbose {
			log.Printf("mode=%s protocol=tcp error=%v", c.mode, writeErr)
		}
	}

	var lastErr error
	for attempt := 1; attempt <= verify; attempt++ {
		if time.Until(end) <= settle {
			return errors.Join(context.DeadlineExceeded, writeErr, lastErr)
		}
		time.Sleep(settle)
		deadline := time.Now().Add(min(timeout, time.Second))
		if end.Before(deadline) {
			deadline = end
		}
		state, err := c.query("verify", attempt, deadline)
		if err == nil && state == target {
			return nil
		}
		if err != nil {
			lastErr = err
			if !Transient(err) {
				break
			}
		} else {
			lastErr = fmt.Errorf("receiver reports %s", PowerState(state))
		}
		if c.verbose && attempt < verify {
			log.Printf("mode=%s protocol=tcp retry_in=%s remaining=%s reason=%v", c.mode, settle, time.Until(end), lastErr)
		}
	}
	return fmt.Errorf("main power %s not confirmed: %w", PowerState(target), errors.Join(writeErr, lastErr))
}

func (c powerClient) connect(phase string, attempt int, deadline time.Time) (net.Conn, error) {
	start := time.Now()
	if !start.Before(deadline) {
		return nil, context.DeadlineExceeded
	}
	conn, err := c.dial(c.address, deadline)
	if c.verbose {
		log.Printf("mode=%s protocol=tcp phase=%s attempt=%d connect=%s remaining=%s error=%v", c.mode, phase, attempt, time.Since(start), time.Until(deadline), err)
	}
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c powerClient) send(conn net.Conn, command byte, data []byte) error {
	packet := commandPacket(command, data)
	if c.verbose {
		log.Printf("TX: % X", packet)
	}
	n, err := conn.Write(packet)
	if err == nil && n != len(packet) {
		return io.ErrShortWrite
	}
	return err
}

func (c powerClient) query(phase string, attempt int, deadline time.Time) (state byte, err error) {
	conn, err := c.connect(phase, attempt, deadline)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if c.verbose {
		start := time.Now()
		defer func() {
			result := "unknown"
			if err == nil {
				result = PowerState(state)
			}
			log.Printf("mode=%s protocol=tcp phase=%s attempt=%d response=%s remaining=%s power=%s error=%v", c.mode, phase, attempt, time.Since(start), time.Until(deadline), result, err)
		}()
	}
	if err := c.send(conn, cmdMainPower, []byte{0xF0}); err != nil {
		return 0, err
	}
	// TCP is a stream. Consume exactly one length-prefixed reply at a time.
	var buf [255 + 6]byte
	for range 16 {
		if _, err := io.ReadFull(conn, buf[:5]); err != nil {
			return 0, err
		}
		frame := buf[:6+int(buf[4])]
		if _, err := io.ReadFull(conn, frame[5:]); err != nil {
			return 0, err
		}
		if c.verbose {
			log.Printf("RX: % X", frame)
		}
		if frame[0] != 0x21 || frame[len(frame)-1] != 0x0D {
			return 0, fmt.Errorf("invalid TCP frame: % X", frame)
		}
		if frame[1] != 1 || frame[2] != cmdMainPower {
			continue
		}
		status, data, err := parseResponse(frame, cmdMainPower)
		if err != nil {
			return 0, err
		}
		data, err = mainPowerPayload(status, data)
		if err != nil {
			return 0, err
		}
		return data[0], nil
	}
	return 0, errors.New("too many unrelated TCP frames waiting for main power")
}
