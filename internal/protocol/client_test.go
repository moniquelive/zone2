package protocol

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeFrame(command, status byte, payload []byte) []byte {
	frame := make([]byte, 0, 6+len(payload))
	frame = append(frame, 0x21, 0x01, command, status, byte(len(payload)))
	frame = append(frame, payload...)
	frame = append(frame, 0x0D)
	return frame
}

type commandRequest struct {
	command byte
	data    []byte
}

func parseCommandRequest(msg []byte) (commandRequest, error) {
	if len(msg) < 5 {
		return commandRequest{}, fmt.Errorf("command too short: %d", len(msg))
	}
	if msg[0] != 0x21 || msg[1] != 0x01 || msg[len(msg)-1] != 0x0D {
		return commandRequest{}, fmt.Errorf("bad command framing: % X", msg)
	}
	if int(msg[3])+5 != len(msg) {
		return commandRequest{}, fmt.Errorf("command length mismatch: % X", msg)
	}
	return commandRequest{command: msg[2], data: append([]byte(nil), msg[4:len(msg)-1]...)}, nil
}

func newTestClient(t *testing.T, handle func(*websocket.Conn, commandRequest, int) error) *Client {
	t.Helper()

	serverErrors := make(chan error, 1)
	reportServerError := func(err error) {
		select {
		case serverErrors <- err:
		default:
		}
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			reportServerError(err)
			return
		}
		defer conn.Close()

		for requestNumber := 0; ; requestNumber++ {
			messageType, msg, err := conn.ReadMessage()
			if err != nil {
				if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseMessageTooBig) || strings.Contains(err.Error(), "unexpected EOF") {
					return
				}
				reportServerError(err)
				return
			}
			if messageType != websocket.BinaryMessage {
				reportServerError(fmt.Errorf("unexpected message type: %d", messageType))
				return
			}

			request, err := parseCommandRequest(msg)
			if err != nil {
				reportServerError(err)
				return
			}
			if err := handle(conn, request, requestNumber); err != nil {
				reportServerError(err)
				return
			}
		}
	}))

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)
	client := NewClient(conn, false, time.Time{})
	client.sleep = func(time.Duration) {}

	t.Cleanup(func() {
		_ = conn.Close()
		server.Close()
		select {
		case err := <-serverErrors:
			if !errors.Is(err, websocket.ErrCloseSent) &&
				!strings.Contains(err.Error(), "use of closed network connection") &&
				!strings.Contains(err.Error(), "connection reset by peer") {
				t.Errorf("test WebSocket server: %v", err)
			}
		default:
		}
	})

	return client
}

func writeFrame(conn *websocket.Conn, command, status byte, payload []byte) error {
	return conn.WriteMessage(websocket.BinaryMessage, makeFrame(command, status, payload))
}

func TestStateFormatting(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{name: "zone2 on", got: Zone2State(1), want: "on"},
		{name: "zone2 unknown is safe off", got: Zone2State(0xFF), want: "off"},
		{name: "main on", got: PowerState(1), want: "on"},
		{name: "main unknown is not standby", got: PowerState(2), want: "unknown"},
		{name: "decode switch on", got: DecodeModeState(DecodeFiveSevenChStereo), want: "on"},
		{name: "other decode mode off", got: DecodeModeState(DecodeStereo), want: "off"},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, tc.got) })
	}
}

func TestStereoDecodeModeNameCoversProtocolValues(t *testing.T) {
	wants := map[byte]string{
		0x01: "Stereo",
		0x04: "Dolby Surround",
		0x07: "Neo:6 Cinema",
		0x08: "Neo:6 Music",
		0x09: "5/7 Ch Stereo",
		0x0A: "DTS Neural:X",
		0x0B: "Logic 16 Immersion",
		0x0C: "DTS Virtual:X",
		0x0D: "Dolby Virtual Height",
		0x0E: "Auro Native",
		0x0F: "Auro-Matic 3D",
		0x10: "Auro-2D",
	}
	for value := 0; value <= 0xFF; value++ {
		want := wants[byte(value)]
		if want == "" {
			want = "---"
		}
		assert.Equal(t, want, StereoDecodeModeName(byte(value)), "mode 0x%02X", value)
	}
}

func TestStereoDecodeModePressesForEveryCyclePair(t *testing.T) {
	for currentIndex, current := range stereoDecodeModeCycle {
		for targetIndex, target := range stereoDecodeModeCycle {
			presses, ok := StereoDecodeModePresses(current, target)
			require.True(t, ok, "current=0x%02X target=0x%02X", current, target)
			want := (targetIndex - currentIndex + len(stereoDecodeModeCycle)) % len(stereoDecodeModeCycle)
			assert.Equal(t, want, presses, "current=0x%02X target=0x%02X", current, target)
		}
	}

	for _, tc := range []struct{ current, target byte }{
		{current: 0xFF, target: DecodeStereo},
		{current: DecodeStereo, target: 0xFF},
		{current: 0xFF, target: 0xFF},
	} {
		_, ok := StereoDecodeModePresses(tc.current, tc.target)
		assert.False(t, ok)
	}
}

func TestIsStereoChannelConfigIsExact(t *testing.T) {
	for value := 0; value <= 0xFF; value++ {
		want := value == channelConfigStereo || value == channelConfigStereoAltA || value == channelConfigStereoAltB
		assert.Equal(t, want, IsStereoChannelConfig(byte(value)), "channel config 0x%02X", value)
	}
}

func TestSplitFramesExtractsAndResynchronizes(t *testing.T) {
	frameA := makeFrame(cmdZone2, 0x00, []byte{0x01, 0x02})
	frameB := makeFrame(cmdMenu, 0x00, []byte{0x10})

	for _, tc := range []struct {
		name string
		msg  []byte
		want [][]byte
	}{
		{
			name: "junk and multiple frames",
			msg:  append(append(append([]byte{0x00, 0x99}, frameA...), 0x22, 0x23), frameB...),
			want: [][]byte{frameA, frameB},
		},
		{
			name: "bad terminator before valid frame",
			msg:  append([]byte{0x21, 0x01, cmdZone2, 0x00, 0x01, 0x99, 0x00}, frameB...),
			want: [][]byte{frameB},
		},
		{
			name: "truncated oversized candidate before valid frame",
			msg:  append([]byte{0x21, 0x01, cmdZone2, 0x00, 0xFF, 0x99}, frameB...),
			want: [][]byte{frameB},
		},
		{
			name: "truncated tail",
			msg:  append(append([]byte{}, frameA...), 0x21, 0x01, cmdZone2),
			want: [][]byte{frameA},
		},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, splitFrames(tc.msg)) })
	}
}

func TestParseResponseBoundariesAndErrors(t *testing.T) {
	maximumPayload := make([]byte, 255)
	for i := range maximumPayload {
		maximumPayload[i] = byte(i)
	}

	for _, payload := range [][]byte{nil, {0x11, 0x22}, maximumPayload} {
		msg := makeFrame(cmdZone2, 0x00, payload)
		status, got, err := parseResponse(msg, cmdZone2)
		require.NoError(t, err)
		assert.Equal(t, byte(0), status)
		assert.True(t, bytes.Equal(payload, got))
	}

	for _, tc := range []struct {
		name    string
		msg     []byte
		expects string
	}{
		{name: "nil", msg: nil, expects: "response too short"},
		{name: "minimum minus one", msg: make([]byte, 5), expects: "response too short"},
		{name: "bad marker", msg: []byte{0x20, 0x01, cmdZone2, 0x00, 0x00, 0x0D}, expects: "bad framing"},
		{name: "bad version", msg: []byte{0x21, 0x02, cmdZone2, 0x00, 0x00, 0x0D}, expects: "bad framing"},
		{name: "unexpected command", msg: makeFrame(cmdMenu, 0x00, []byte{0x01}), expects: "unexpected command"},
		{name: "missing terminator", msg: []byte{0x21, 0x01, cmdZone2, 0x00, 0x01, 0x99, 0x00}, expects: "missing terminator"},
		{name: "declared too long", msg: []byte{0x21, 0x01, cmdZone2, 0x00, 0x02, 0x99, 0x0D}, expects: "length mismatch"},
		{name: "declared too short", msg: []byte{0x21, 0x01, cmdZone2, 0x00, 0x00, 0x99, 0x0D}, expects: "length mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parseResponse(tc.msg, cmdZone2)
			require.ErrorContains(t, err, tc.expects)
		})
	}
}

func TestClientQueriesSendExpectedCommands(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command byte
		payload []byte
		query   func(*Client) ([]byte, error)
		want    []byte
	}{
		{name: "menu", command: cmdMenu, payload: []byte{0x10}, query: func(c *Client) ([]byte, error) {
			value, err := c.QueryMenuState(time.Second)
			return []byte{value}, err
		}, want: []byte{0x10}},
		{name: "incoming format", command: cmdIncomingFormat, payload: []byte{0x00, channelConfigStereo}, query: func(c *Client) ([]byte, error) {
			format, channels, err := c.QueryIncomingAudioFormat(time.Second)
			return []byte{format, channels}, err
		}, want: []byte{0x00, channelConfigStereo}},
		{name: "no audio detected", command: cmdIncomingFormat, payload: []byte{0x15, 0x21}, query: func(c *Client) ([]byte, error) {
			format, channels, err := c.QueryIncomingAudioFormat(time.Second)
			return []byte{format, channels}, err
		}, want: []byte{0x15, 0x21}},
		{name: "main power", command: cmdMainPower, payload: []byte{0x01}, query: func(c *Client) ([]byte, error) {
			value, err := c.QueryMainPower(time.Second)
			return []byte{value}, err
		}, want: []byte{0x01}},
		{name: "stereo decode", command: cmdStereoDecode, payload: []byte{DecodeFiveSevenChStereo}, query: func(c *Client) ([]byte, error) {
			value, err := c.QueryStereoDecodeMode(time.Second)
			return []byte{value}, err
		}, want: []byte{DecodeFiveSevenChStereo}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
				if request.command != tc.command || !bytes.Equal([]byte{0xF0}, request.data) {
					return fmt.Errorf("unexpected request: command=0x%02X data=% X", request.command, request.data)
				}
				return writeFrame(conn, tc.command, 0, tc.payload)
			})

			got, err := tc.query(client)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClientQueryRejectsInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  byte
		payload []byte
		wantErr string
	}{
		{name: "receiver error", status: 0x82, payload: []byte{0}, wantErr: "menu query failed: status=0x82"},
		{name: "short payload", status: 0, payload: nil, wantErr: "menu payload too short: 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
				return writeFrame(conn, request.command, tc.status, tc.payload)
			})
			_, err := client.QueryMenuState(100 * time.Millisecond)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	client := &Client{}
	_, err := client.QueryMenuState(0)
	require.ErrorContains(t, err, "timeout must be positive")

	closedClient := newTestClient(t, func(*websocket.Conn, commandRequest, int) error { return nil })
	require.NoError(t, closedClient.conn.Close())
	_, err = closedClient.QueryMenuState(time.Second)
	require.Error(t, err)
}

func TestReadMessageFiltersNoiseAndFindsBundledCommand(t *testing.T) {
	client := newTestClient(t, func(conn *websocket.Conn, _ commandRequest, _ int) error {
		if err := conn.WriteMessage(websocket.TextMessage, []byte("noise")); err != nil {
			return err
		}
		if err := writeFrame(conn, cmdMainPower, 0, []byte{1}); err != nil {
			return err
		}
		malformedMenu := makeFrame(cmdMenu, 0, []byte{0x11})
		malformedMenu[1] = 0x02
		bundled := append(makeFrame(cmdZone2, 0, make([]byte, 6)), malformedMenu...)
		bundled = append(bundled, makeFrame(cmdMenu, 0, []byte{0x22})...)
		return conn.WriteMessage(websocket.BinaryMessage, bundled)
	})

	got, err := client.QueryMenuState(time.Second)
	require.NoError(t, err)
	assert.Equal(t, byte(0x22), got)
}

func TestInvalidStatesAreNotReportedAsOff(t *testing.T) {
	for _, tc := range []struct {
		command byte
		payload []byte
	}{
		{cmdMainPower, []byte{0xFF}},
		{cmdMainPower, []byte{0, 1}},
		{cmdIncomingFormat, []byte{0x15, 0x02}},
		{cmdIncomingFormat, []byte{0x00, 0x21}},
		{cmdIncomingFormat, []byte{0, 0xFF}},
		{cmdStereoDecode, []byte{0xFF}},
	} {
		t.Run(fmt.Sprintf("%02X/%X", tc.command, tc.payload), func(t *testing.T) {
			client := newTestClient(t, func(conn *websocket.Conn, req commandRequest, _ int) error {
				return writeFrame(conn, req.command, 0, tc.payload)
			})
			const timeout = 100 * time.Millisecond
			var err error
			switch tc.command {
			case cmdMainPower:
				_, err = client.QueryMainPower(timeout)
			case cmdIncomingFormat:
				_, _, err = client.QueryIncomingAudioFormat(timeout)
			case cmdStereoDecode:
				_, err = client.QueryStereoDecodeMode(timeout)
			}
			require.ErrorContains(t, err, "invalid")
		})
	}
}

func TestClientQueryTimeoutAndMessageLimit(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		client := newTestClient(t, func(*websocket.Conn, commandRequest, int) error { return nil })
		_, err := client.QueryMenuState(20 * time.Millisecond)
		require.ErrorContains(t, err, "timed out waiting for command 0x14")
	})

	t.Run("oversized message", func(t *testing.T) {
		client := newTestClient(t, func(conn *websocket.Conn, _ commandRequest, _ int) error {
			return conn.WriteMessage(websocket.BinaryMessage, make([]byte, maxMessageSize+1))
		})
		_, err := client.QueryMenuState(time.Second)
		require.ErrorContains(t, err, "read limit exceeded")
	})
}

func TestQueryZone2ModelFindsCompleteResponseWithoutResending(t *testing.T) {
	var requests atomic.Int32
	client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, requestNumber int) error {
		requests.Add(1)
		if request.command != cmdZone2 {
			return fmt.Errorf("unexpected command: 0x%02X", request.command)
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, []byte{0x21, 0x01, cmdZone2, 0, 1, 0x99, 0}); err != nil {
			return err
		}
		msg := makeFrame(cmdZone2, 0x85, nil)
		msg = append(msg, makeFrame(cmdZone2, 0, nil)...)
		msg = append(msg, makeFrame(cmdZone2, 0, []byte{1, 0xFF, 2, 3, 4, 5})...)
		msg = append(msg, makeFrame(cmdZone2, 0, []byte{1, 1, 2, 3, 4, 5})...)
		return conn.WriteMessage(websocket.BinaryMessage, msg)
	})

	model, err := client.QueryZone2Model(time.Second)
	require.NoError(t, err)
	assert.Equal(t, [6]byte{1, 1, 2, 3, 4, 5}, model)
	assert.Equal(t, int32(1), requests.Load())
}

func TestQueryZone2ModelReportsTerminalFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  byte
		payload []byte
		wantErr string
	}{
		{name: "receiver error", status: 0x84, payload: nil, wantErr: "zone2 query failed: status=0x84"},
		{name: "invalid state", status: 0x85, wantErr: "status=0x85"},
		{name: "bad power", payload: []byte{0, 0xFF, 0, 0, 0, 0}, wantErr: "invalid zone2 payload"},
		{name: "short model", status: 0, payload: make([]byte, 5), wantErr: "zone2 payload too short: 5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(conn *websocket.Conn, _ commandRequest, _ int) error {
				return writeFrame(conn, cmdZone2, tc.status, tc.payload)
			})
			_, err := client.QueryZone2Model(100 * time.Millisecond)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("malformed frame retains cause without reusing connection", func(t *testing.T) {
		var requests atomic.Int32
		client := newTestClient(t, func(conn *websocket.Conn, _ commandRequest, _ int) error {
			requests.Add(1)
			return conn.WriteMessage(websocket.BinaryMessage, []byte{0x21, 0x01, cmdZone2, 0, 1, 0x99, 0})
		})
		_, err := client.QueryZone2Model(100 * time.Millisecond)
		require.ErrorContains(t, err, "missing terminator")
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		assert.True(t, netErr.Timeout())
		assert.Equal(t, int32(1), requests.Load())
	})
}

func TestSetZone2StatusSupportsOptionalAcknowledgement(t *testing.T) {
	for _, ackMode := range []string{"none", "separate", "bundled"} {
		t.Run("ack="+ackMode, func(t *testing.T) {
			var requests atomic.Int32
			client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
				requests.Add(1)
				if len(request.data) == 6 {
					if request.data[1] != 1 {
						return fmt.Errorf("write target was 0x%02X", request.data[1])
					}
					if ackMode == "separate" {
						return writeFrame(conn, cmdZone2, 0, nil)
					}
					return nil
				}
				if ackMode == "bundled" {
					responses := append(makeFrame(cmdZone2, 0, nil), makeFrame(cmdZone2, 0, []byte{0, 1, 2, 3, 4, 5})...)
					return conn.WriteMessage(websocket.BinaryMessage, responses)
				}
				return writeFrame(conn, cmdZone2, 0, []byte{0, 1, 2, 3, 4, 5})
			})

			updated, err := client.SetZone2Status([6]byte{}, 1, time.Second, 1)
			require.NoError(t, err)
			assert.Equal(t, byte(1), updated[1])
			assert.Equal(t, int32(2), requests.Load())
		})
	}
}

func TestSetZone2StatusValidationRetriesAndFailures(t *testing.T) {
	t.Run("no-op avoids I/O", func(t *testing.T) {
		client := &Client{}
		current := [6]byte{0, 1}
		got, err := client.SetZone2Status(current, 1, time.Second, 1)
		require.NoError(t, err)
		assert.Equal(t, current, got)
	})

	t.Run("invalid target rejected even when current matches", func(t *testing.T) {
		client := &Client{}
		current := [6]byte{0, 2}
		_, err := client.SetZone2Status(current, 2, time.Second, 1)
		require.ErrorContains(t, err, "invalid zone2 power target")
	})

	t.Run("resource-exhausting verification count rejected", func(t *testing.T) {
		client := &Client{}
		_, err := client.SetZone2Status([6]byte{}, 1, time.Second, MaxVerificationAttempts+1)
		require.ErrorContains(t, err, "verification attempts must not exceed 100")
	})

	t.Run("state takes multiple verification attempts", func(t *testing.T) {
		var queries atomic.Int32
		client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
			if len(request.data) == 6 {
				return nil
			}
			query := queries.Add(1)
			state := byte(0)
			if query == 2 {
				state = 1
			}
			return writeFrame(conn, cmdZone2, 0, []byte{0, state, 0, 0, 0, 0})
		})
		updated, err := client.SetZone2Status([6]byte{}, 1, time.Second, 2)
		require.NoError(t, err)
		assert.Equal(t, byte(1), updated[1])
		assert.Equal(t, int32(2), queries.Load())
	})

	t.Run("negative write acknowledgement is not masked", func(t *testing.T) {
		client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
			if len(request.data) == 6 {
				return writeFrame(conn, cmdZone2, 0x82, nil)
			}
			return writeFrame(conn, cmdZone2, 0, make([]byte, 6))
		})
		_, err := client.SetZone2Status([6]byte{}, 1, time.Second, 3)
		require.ErrorContains(t, err, "zone2 write failed: status=0x82")
	})

	t.Run("busy verification response is retried", func(t *testing.T) {
		client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, requestNumber int) error {
			if len(request.data) == 6 {
				return nil
			}
			if requestNumber == 1 {
				return writeFrame(conn, cmdZone2, 0x85, nil)
			}
			return writeFrame(conn, cmdZone2, 0, []byte{0, 1, 0, 0, 0, 0})
		})
		updated, err := client.SetZone2Status([6]byte{}, 1, time.Second, 1)
		require.NoError(t, err)
		assert.Equal(t, byte(1), updated[1])
	})

	t.Run("two short post-write responses are bounded", func(t *testing.T) {
		client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
			if len(request.data) == 6 {
				return nil
			}
			if err := writeFrame(conn, cmdZone2, 0, nil); err != nil {
				return err
			}
			return writeFrame(conn, cmdZone2, 0, []byte{1})
		})
		_, err := client.SetZone2Status([6]byte{}, 1, time.Second, 1)
		require.ErrorContains(t, err, "zone2 payload too short after write")
	})

	t.Run("verification exhaustion returns last state", func(t *testing.T) {
		client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
			if len(request.data) == 6 {
				return nil
			}
			return writeFrame(conn, cmdZone2, 0, []byte{0, 0, 9, 8, 7, 6})
		})
		last, err := client.SetZone2Status([6]byte{}, 1, time.Second, 0)
		require.ErrorContains(t, err, "zone2 write did not stick")
		assert.Equal(t, [6]byte{0, 0, 9, 8, 7, 6}, last)
	})
}

func TestSetStereoDecodeModeAdvancesAndValidates(t *testing.T) {
	t.Run("no-op avoids I/O", func(t *testing.T) {
		client := &Client{}
		updated, err := client.SetStereoDecodeMode(DecodeStereo, DecodeStereo, time.Second, 1)
		require.NoError(t, err)
		assert.Equal(t, byte(DecodeStereo), updated)
	})

	t.Run("advances one cycle step at a time", func(t *testing.T) {
		state := byte(DecodeStereo)
		var presses atomic.Int32
		client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
			switch request.command {
			case cmdRemote:
				if !bytes.Equal([]byte{remoteMainZone, remoteDecodeModeNext}, request.data) {
					return fmt.Errorf("unexpected remote data: % X", request.data)
				}
				presses.Add(1)
				index := 0
				for i, mode := range stereoDecodeModeCycle {
					if mode == state {
						index = i
					}
				}
				state = stereoDecodeModeCycle[(index+1)%len(stereoDecodeModeCycle)]
				return nil
			case cmdStereoDecode:
				return writeFrame(conn, cmdStereoDecode, 0, []byte{state})
			default:
				return fmt.Errorf("unexpected command: 0x%02X", request.command)
			}
		})

		updated, err := client.SetStereoDecodeMode(DecodeStereo, 0x04, time.Second, 1)
		require.NoError(t, err)
		assert.Equal(t, byte(0x04), updated)
		assert.Equal(t, int32(2), presses.Load())
	})

	t.Run("unknown target rejected before no-op", func(t *testing.T) {
		client := &Client{}
		_, err := client.SetStereoDecodeMode(0xFF, 0xFF, time.Second, 1)
		require.ErrorContains(t, err, "invalid stereo decode target")
	})

	t.Run("unknown current rejected without I/O", func(t *testing.T) {
		client := &Client{}
		_, err := client.SetStereoDecodeMode(0xFF, DecodeStereo, time.Second, 1)
		require.ErrorContains(t, err, "cannot calculate decode mode cycle")
	})

	t.Run("resource-exhausting verification count rejected", func(t *testing.T) {
		client := &Client{}
		_, err := client.SetStereoDecodeMode(DecodeStereo, DecodeFiveSevenChStereo, time.Second, MaxVerificationAttempts+1)
		require.ErrorContains(t, err, "verification attempts must not exceed 100")
	})

	t.Run("stalled receiver never repeats a press", func(t *testing.T) {
		var presses atomic.Int32
		var queries atomic.Int32
		client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
			if request.command == cmdRemote {
				presses.Add(1)
				return nil
			}
			queries.Add(1)
			return writeFrame(conn, cmdStereoDecode, 0, []byte{DecodeStereo})
		})
		last, err := client.SetStereoDecodeMode(DecodeStereo, DecodeFiveSevenChStereo, time.Second, 6)
		require.ErrorContains(t, err, "decode mode did not advance from Stereo")
		assert.Equal(t, byte(DecodeStereo), last)
		assert.Equal(t, int32(1), presses.Load())
		assert.Equal(t, int32(6), queries.Load())
	})

	t.Run("corrupt cycle transitions remain bounded", func(t *testing.T) {
		state := byte(DecodeStereo)
		var presses atomic.Int32
		client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
			if request.command == cmdRemote {
				presses.Add(1)
				if state == DecodeStereo {
					state = 0x04
				} else {
					state = DecodeStereo
				}
				return nil
			}
			return writeFrame(conn, cmdStereoDecode, 0, []byte{state})
		})

		last, err := client.SetStereoDecodeMode(DecodeStereo, DecodeFiveSevenChStereo, time.Second, 1)
		require.ErrorContains(t, err, "decode mode did not reach 5/7 Ch Stereo")
		assert.Equal(t, byte(0x04), last)
		assert.Equal(t, int32(len(stereoDecodeModeCycle)), presses.Load())
	})
}

func TestClientSerializesConcurrentOperations(t *testing.T) {
	client := newTestClient(t, func(conn *websocket.Conn, request commandRequest, _ int) error {
		switch request.command {
		case cmdMenu:
			return writeFrame(conn, cmdMenu, 0, []byte{0x44})
		case cmdMainPower:
			return writeFrame(conn, cmdMainPower, 0, []byte{1})
		default:
			return fmt.Errorf("unexpected command: 0x%02X", request.command)
		}
	})

	const goroutines = 32
	errs := make(chan error, goroutines)
	var start sync.WaitGroup
	start.Add(1)
	var done sync.WaitGroup
	done.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(index int) {
			defer done.Done()
			start.Wait()
			if index%2 == 0 {
				value, err := client.QueryMenuState(time.Second)
				if err == nil && value != 0x44 {
					err = fmt.Errorf("menu value = 0x%02X", value)
				}
				errs <- err
				return
			}
			value, err := client.QueryMainPower(time.Second)
			if err == nil && value != 1 {
				err = fmt.Errorf("power value = 0x%02X", value)
			}
			errs <- err
		}(i)
	}
	start.Done()
	done.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func FuzzSplitFramesNeverReturnsMalformedBounds(f *testing.F) {
	f.Add([]byte{})
	f.Add(makeFrame(cmdMenu, 0, []byte{1}))
	f.Add(append([]byte{0x21, 0x01, cmdZone2, 0, 0xFF}, makeFrame(cmdMenu, 0, nil)...))

	f.Fuzz(func(t *testing.T, msg []byte) {
		for _, frame := range splitFrames(msg) {
			require.GreaterOrEqual(t, len(frame), 6)
			assert.Equal(t, byte(0x21), frame[0])
			assert.Equal(t, byte(0x0D), frame[len(frame)-1])
			assert.Equal(t, int(frame[4])+6, len(frame))
		}
	})
}

func FuzzParseResponseNeverPanics(f *testing.F) {
	f.Add([]byte{})
	f.Add(makeFrame(cmdZone2, 0, []byte{1, 2, 3}))
	f.Add([]byte{0x21, 0x01, cmdZone2, 0, 0xFF, 0x0D})

	f.Fuzz(func(t *testing.T, msg []byte) {
		status, payload, err := parseResponse(msg, cmdZone2)
		if err == nil {
			require.GreaterOrEqual(t, len(msg), 6)
			assert.Equal(t, msg[3], status)
			assert.Equal(t, msg[5:len(msg)-1], payload)
		}
	})
}
