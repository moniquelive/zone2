package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/moniquelive/zone2/internal/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAVRClient struct {
	mainPower        byte
	mainPowerErr     error
	incomingFormat   byte
	incomingChannels byte
	incomingErr      error
	decodeMode       byte
	decodeQueryErr   error
	decodeSetResult  byte
	decodeSetErr     error
	zoneModel        [6]byte
	zoneQueryErr     error
	zoneSetResult    [6]byte
	zoneSetErr       error

	incomingCalls    int
	decodeQueryCalls int
	decodeSetCalls   int
	decodeCurrent    byte
	decodeTarget     byte
	zoneQueryCalls   int
	zoneSetCalls     int
	zoneTarget       byte
	setTimeout       time.Duration
	setAttempts      int
}

func (f *fakeAVRClient) QueryMainPower(time.Duration) (byte, error) {
	return f.mainPower, f.mainPowerErr
}

func (f *fakeAVRClient) QueryIncomingAudioFormat(time.Duration) (byte, byte, error) {
	f.incomingCalls++
	return f.incomingFormat, f.incomingChannels, f.incomingErr
}

func (f *fakeAVRClient) QueryStereoDecodeMode(time.Duration) (byte, error) {
	f.decodeQueryCalls++
	return f.decodeMode, f.decodeQueryErr
}

func (f *fakeAVRClient) SetStereoDecodeMode(current, target byte, timeout time.Duration, attempts int) (byte, error) {
	f.decodeSetCalls++
	f.decodeCurrent = current
	f.decodeTarget = target
	f.setTimeout = timeout
	f.setAttempts = attempts
	return f.decodeSetResult, f.decodeSetErr
}

func (f *fakeAVRClient) QueryZone2Model(time.Duration) ([6]byte, error) {
	f.zoneQueryCalls++
	return f.zoneModel, f.zoneQueryErr
}

func (f *fakeAVRClient) SetZone2Status(_ [6]byte, target byte, timeout time.Duration, attempts int) ([6]byte, error) {
	f.zoneSetCalls++
	f.zoneTarget = target
	f.setTimeout = timeout
	f.setAttempts = attempts
	return f.zoneSetResult, f.zoneSetErr
}

func TestWSHostNormalizesIPv4HostnamesAndIPv6(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
	}{
		{input: "receiver.local", want: "receiver.local:50001"},
		{input: " 192.0.2.10 ", want: "192.0.2.10:50001"},
		{input: "receiver.local:12345", want: "receiver.local:12345"},
		{input: "2001:db8::1", want: "[2001:db8::1]:50001"},
		{input: "[2001:db8::1]", want: "[2001:db8::1]:50001"},
		{input: "[2001:db8::1]:12345", want: "[2001:db8::1]:12345"},
		{input: "fe80::1%en0", want: "[fe80::1%en0]:50001"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := wsHost(tc.input)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestWSHostRejectsMalformedOrAmbiguousInput(t *testing.T) {
	for _, input := range []string{"", "   ", "ws://receiver.local", "receiver.local/path", "user@receiver.local", "bad host", "receiver.local:", "receiver.local:0", "receiver.local:65536", "receiver.local:http", ":50001", "host:123:456", "[not-ip]", "[host]"} {
		t.Run(input, func(t *testing.T) {
			_, err := wsHost(input)
			require.Error(t, err)
		})
	}
}

type recordingDialer struct {
	calls int
	url   string
	err   error
}

func (d *recordingDialer) DialContext(_ context.Context, url string, _ http.Header) (*websocket.Conn, *http.Response, error) {
	d.calls++
	d.url = url
	return nil, nil, d.err
}

func TestRunValidatesAllArgumentsBeforeDialing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "missing host", args: nil, wantErr: "-host is required"},
		{name: "unknown flag", args: []string{"-wat"}, wantErr: "flag provided but not defined"},
		{name: "positional argument", args: []string{"-host", "avr", "extra"}, wantErr: "unexpected positional arguments"},
		{name: "invalid mode", args: []string{"-host", "avr", "-mode", "explode"}, wantErr: "mode must be"},
		{name: "zero timeout", args: []string{"-host", "avr", "-timeout", "0s"}, wantErr: "timeout must be positive"},
		{name: "negative timeout", args: []string{"-host", "avr", "-timeout", "-1s"}, wantErr: "timeout must be positive"},
		{name: "zero verification attempts", args: []string{"-host", "avr", "-verify", "0"}, wantErr: "verify attempts must be at least 1"},
		{name: "excessive verification attempts", args: []string{"-host", "avr", "-verify", "101"}, wantErr: "verify attempts must not exceed 100"},
		{name: "malformed host", args: []string{"-host", "ws://avr"}, wantErr: "invalid AVR host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialer := &recordingDialer{err: errors.New("must not dial")}
			err := run(tc.args, &bytes.Buffer{}, dialer)
			require.ErrorContains(t, err, tc.wantErr)
			assert.Zero(t, dialer.calls)
		})
	}

	dialErr := errors.New("dial failed")
	dialer := &recordingDialer{err: dialErr}
	err := run([]string{"-host", " 2001:db8::1 ", "-mode", " STATUS "}, &bytes.Buffer{}, dialer)
	require.ErrorIs(t, err, dialErr)
	assert.Equal(t, 1, dialer.calls)
	assert.Equal(t, "ws://[2001:db8::1]:50001/", dialer.url)

	t.Run("help is successful and does not dial", func(t *testing.T) {
		dialer := &recordingDialer{err: errors.New("must not dial")}
		var output bytes.Buffer
		err := run([]string{"-help"}, &output, dialer)
		require.NoError(t, err)
		assert.Zero(t, dialer.calls)
		assert.Contains(t, output.String(), "Usage of zone2:")
		assert.Contains(t, output.String(), "-host")
	})

	t.Run("unused verification count does not block a read", func(t *testing.T) {
		dialer := &recordingDialer{err: dialErr}
		err := run([]string{"-host", "avr", "-mode", "status", "-verify", "0"}, &bytes.Buffer{}, dialer)
		require.ErrorIs(t, err, dialErr)
		assert.Equal(t, 1, dialer.calls)
	})
}

func TestExecuteOperations(t *testing.T) {
	const timeout = 37 * time.Millisecond
	const attempts = 3

	for _, tc := range []struct {
		name       string
		operation  string
		client     fakeAVRClient
		wantOutput string
		wantTarget byte
		wantSet    string
	}{
		{name: "main status", operation: "main-status", client: fakeAVRClient{mainPower: 1}, wantOutput: "on\n"},
		{name: "standby", operation: "decode-status", client: fakeAVRClient{incomingErr: errors.New("audio asleep")}, wantOutput: "off\n"},
		{name: "no audio detected", operation: "decode-status", client: fakeAVRClient{mainPower: 1, incomingFormat: 0x15, incomingChannels: 0x21, decodeQueryErr: errors.New("no audio")}, wantOutput: "off\n"},
		{name: "decode status non-stereo short circuits", operation: "decode-status", client: fakeAVRClient{mainPower: 1, incomingChannels: 0x0A, decodeMode: protocol.DecodeFiveSevenChStereo}, wantOutput: "off\n"},
		{name: "decode status stereo", operation: "decode-status", client: fakeAVRClient{mainPower: 1, incomingChannels: 0x02, decodeMode: protocol.DecodeFiveSevenChStereo}, wantOutput: "on\n"},
		{name: "decode status plain stereo", operation: "decode-status", client: fakeAVRClient{mainPower: 1, incomingChannels: 0x02, decodeMode: protocol.DecodeStereo}, wantOutput: "off\n"},
		{name: "decode on", operation: "decode-on", client: fakeAVRClient{incomingChannels: 0x02, decodeMode: protocol.DecodeStereo, decodeSetResult: protocol.DecodeFiveSevenChStereo}, wantOutput: "on\n", wantTarget: protocol.DecodeFiveSevenChStereo, wantSet: "decode"},
		{name: "decode off", operation: "decode-off", client: fakeAVRClient{incomingChannels: 0x0E, decodeMode: protocol.DecodeFiveSevenChStereo, decodeSetResult: protocol.DecodeStereo}, wantOutput: "off\n", wantTarget: protocol.DecodeStereo, wantSet: "decode"},
		{name: "zone status", operation: "status", client: fakeAVRClient{mainPowerErr: errors.New("independent"), zoneModel: [6]byte{0, 1}}, wantOutput: "on\n"},
		{name: "zone on", operation: "on", client: fakeAVRClient{zoneModel: [6]byte{0, 0}, zoneSetResult: [6]byte{0, 1}}, wantOutput: "on\n", wantTarget: 1, wantSet: "zone"},
		{name: "zone off", operation: "off", client: fakeAVRClient{zoneModel: [6]byte{0, 1}, zoneSetResult: [6]byte{0, 0}}, wantOutput: "off\n", wantTarget: 0, wantSet: "zone"},
		{name: "toggle from off", operation: "toggle", client: fakeAVRClient{zoneModel: [6]byte{0, 0}, zoneSetResult: [6]byte{0, 1}}, wantOutput: "on\n", wantTarget: 1, wantSet: "zone"},
		{name: "toggle unknown state to safe off", operation: "toggle", client: fakeAVRClient{zoneModel: [6]byte{0, 0xFF}, zoneSetResult: [6]byte{0, 0}}, wantOutput: "off\n", wantTarget: 0, wantSet: "zone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := tc.client
			var output bytes.Buffer
			err := execute(tc.operation, &client, timeout, attempts, &output)
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, output.String())

			switch tc.wantSet {
			case "decode":
				assert.Equal(t, 1, client.decodeSetCalls)
				assert.Equal(t, tc.wantTarget, client.decodeTarget)
				assert.Equal(t, client.decodeMode, client.decodeCurrent)
				assert.Equal(t, timeout, client.setTimeout)
				assert.Equal(t, attempts, client.setAttempts)
			case "zone":
				assert.Equal(t, 1, client.zoneSetCalls)
				assert.Equal(t, tc.wantTarget, client.zoneTarget)
				assert.Equal(t, timeout, client.setTimeout)
				assert.Equal(t, attempts, client.setAttempts)
			}
			if tc.name == "decode status non-stereo short circuits" {
				assert.Equal(t, 1, client.incomingCalls)
				assert.Zero(t, client.decodeQueryCalls)
			}
			if tc.name == "standby" {
				assert.Zero(t, client.incomingCalls)
				assert.Zero(t, client.decodeQueryCalls)
			}
		})
	}
}

func TestExecutePropagatesErrorsAndStopsDependentWork(t *testing.T) {
	sentinel := errors.New("receiver unavailable")
	for _, tc := range []struct {
		name      string
		operation string
		client    fakeAVRClient
	}{
		{name: "main query", operation: "main-status", client: fakeAVRClient{mainPowerErr: sentinel}},
		{name: "standby not confirmed", operation: "decode-status", client: fakeAVRClient{mainPowerErr: sentinel}},
		{name: "incoming format", operation: "decode-status", client: fakeAVRClient{mainPower: 1, incomingErr: sentinel}},
		{name: "decode query", operation: "decode-on", client: fakeAVRClient{incomingChannels: 0x02, decodeQueryErr: sentinel}},
		{name: "decode set", operation: "decode-on", client: fakeAVRClient{incomingChannels: 0x02, decodeSetErr: sentinel}},
		{name: "zone query", operation: "status", client: fakeAVRClient{zoneQueryErr: sentinel}},
		{name: "zone set", operation: "on", client: fakeAVRClient{zoneSetErr: sentinel}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := tc.client
			err := execute(tc.operation, &client, time.Second, 1, &bytes.Buffer{})
			require.ErrorIs(t, err, sentinel)
		})
	}

	client := &fakeAVRClient{incomingChannels: 0x0A}
	err := execute("decode-on", client, time.Second, 1, &bytes.Buffer{})
	require.ErrorContains(t, err, "current incoming audio is not stereo")
	assert.Zero(t, client.decodeQueryCalls)
	assert.Zero(t, client.decodeSetCalls)

	err = execute("invalid", &fakeAVRClient{}, time.Second, 1, &bytes.Buffer{})
	require.ErrorContains(t, err, "unsupported operation")
}

func TestReadRecoveryAndDeadline(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantCalls int32
		wantError string
	}{
		{"timeout", 2, ""},
		{"interrupted", 2, ""},
		{"handshake", 2, ""},
		{"invalid state", 3, "0x85"},
		{"silent", 3, "timed out"},
		{"permanent rejection", 1, "0x82"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := calls.Add(1)
				if tc.name == "handshake" && attempt == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				var upgrader websocket.Upgrader
				conn, err := upgrader.Upgrade(w, r, nil)
				if !assert.NoError(t, err) {
					return
				}
				defer conn.Close()
				_, request, err := conn.ReadMessage()
				if !assert.NoError(t, err) || !assert.Equal(t, []byte{0x21, 1, 0x2F, 1, 0xF0, 13}, request) {
					return
				}
				switch {
				case tc.name == "silent" || tc.name == "timeout" && attempt == 1:
					conn.SetReadDeadline(time.Now().Add(time.Second))
					conn.ReadMessage()
					return
				case tc.name == "interrupted" && attempt == 1:
					return
				case tc.name == "invalid state":
					conn.WriteMessage(websocket.BinaryMessage, []byte{0x21, 1, 0x2F, 0x85, 0, 13})
				case tc.name == "permanent rejection":
					conn.WriteMessage(websocket.BinaryMessage, []byte{0x21, 1, 0x2F, 0x82, 0, 13})
				default:
					conn.WriteMessage(websocket.BinaryMessage, []byte{0x21, 1, 0x2F, 0, 6, 0, 1, 0, 0, 0, 0, 13})
				}
			}))
			defer server.Close()
			var output, diagnostics bytes.Buffer
			defer log.SetOutput(log.Writer())
			log.SetOutput(&diagnostics)
			start := time.Now()
			err := run([]string{"-host", strings.TrimPrefix(server.URL, "http://"), "-mode", "status", "-timeout", "600ms", "-verbose"}, &output, websocket.DefaultDialer)
			assert.Less(t, time.Since(start), 900*time.Millisecond)
			assert.Equal(t, tc.wantCalls, calls.Load())
			assert.Contains(t, diagnostics.String(), "command=0x2F")
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				assert.Empty(t, output.String())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "on\n", output.String())
			assert.Contains(t, diagnostics.String(), "attempt=2")
		})
	}
}

func TestWritesNeverReconnect(t *testing.T) {
	for _, mode := range []string{"toggle", "on", "off", "decode-on", "decode-off"} {
		dialer := &recordingDialer{err: context.DeadlineExceeded}
		err := run([]string{"-host", "avr", "-mode", mode}, &bytes.Buffer{}, dialer)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 1, dialer.calls)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestExecuteReportsOutputFailures(t *testing.T) {
	err := execute("main-status", &fakeAVRClient{mainPower: 1}, time.Second, 1, failingWriter{})
	require.EqualError(t, err, "write failed")
}

func TestOperationClassificationIsExact(t *testing.T) {
	writeOperations := map[string]bool{
		"on": true, "off": true, "toggle": true, "status": false,
		"main-status": false, "decode-on": true, "decode-off": true, "decode-status": false,
	}
	for operation, isWrite := range writeOperations {
		assert.True(t, validOperation(operation), operation)
		assert.Equal(t, isWrite, isWriteOperation(operation), operation)
	}
	for _, operation := range []string{"", "ON", "status ", "decode", "restart"} {
		assert.False(t, validOperation(operation), operation)
		assert.False(t, isWriteOperation(operation), operation)
	}
}
