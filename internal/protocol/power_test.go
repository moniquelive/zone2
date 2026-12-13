package protocol

import (
	"bytes"
	"context"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type uncertainPowerConn struct {
	net.Conn
	reply   *bytes.Reader
	toggles *int
}

func (c uncertainPowerConn) SetDeadline(time.Time) error { return nil }
func (c uncertainPowerConn) Close() error                { return nil }
func (c uncertainPowerConn) Read(p []byte) (int, error)  { return c.reply.Read(p) }
func (c uncertainPowerConn) Write(p []byte) (int, error) {
	if p[2] == cmdRemote {
		*c.toggles++
		return 3, os.ErrDeadlineExceeded
	}
	return len(p), nil
}

func TestPartialToggleOnlyRetriesReads(t *testing.T) {
	for _, tc := range []struct {
		name      string
		confirmed bool
		verify    int
	}{
		{"confirmed after write timeout", true, 2},
		{"unconfirmed after write timeout", false, 2},
		{"global deadline wins over verify", false, MaxVerificationAttempts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var toggles, calls int
				start := time.Now()
				end := start.Add(mainPowerBudget)
				client := powerClient{dial: func(_ string, deadline time.Time) (net.Conn, error) {
					assert.False(t, deadline.After(end))
					calls++
					state := byte(0)
					if calls == 4 && tc.confirmed {
						state = 1
					}
					reply := makeFrame(cmdMainPower, 0, []byte{state})
					return uncertainPowerConn{reply: bytes.NewReader(reply), toggles: &toggles}, nil
				}}
				err := client.set(1, 4*time.Second, tc.verify, end)
				assert.Equal(t, 1, toggles)
				assert.LessOrEqual(t, time.Since(start), mainPowerBudget)
				if tc.verify == MaxVerificationAttempts {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					assert.Less(t, calls, tc.verify+2)
					return
				}
				assert.Equal(t, 4, calls)
				if tc.confirmed {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, os.ErrDeadlineExceeded)
					require.ErrorContains(t, err, "delivery uncertain")
				}
			})
		})
	}
}
