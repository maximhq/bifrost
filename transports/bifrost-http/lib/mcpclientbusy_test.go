package lib

import (
	"errors"
	"fmt"
	"testing"

	"github.com/maximhq/bifrost/core/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRetryWhileMCPClientBusyWaitsOutOnlyABusyClient checks that a runtime call refused because
// another operation holds the client is made again until the attempts run out, and that any other
// result, success included, is returned from the first attempt.
func TestRetryWhileMCPClientBusyWaitsOutOnlyABusyClient(t *testing.T) {
	SetLogger(&testLogger{})
	busy := fmt.Errorf("mcp client client-1: %w", mcp.ErrMCPClientBusy)
	for _, tc := range []struct {
		name  string
		err   error
		calls int
	}{
		{"busy", busy, mcpClientBusyRetries},
		{"refused", errors.New("failed to reconnect: upstream answered 401"), 1},
		{"applied", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := retryWhileMCPClientBusy("client-1", func() error { calls++; return tc.err })
			require.Equal(t, tc.err, err)
			assert.Equal(t, tc.calls, calls)
		})
	}
}
