//go:build stdio_lifecycle_test

package mcp

import (
	"fmt"
	"sync/atomic"
)

// HoldSTDIOReapForTest suppresses only the Wait observation, not Close or the
// actual process exit. It is available only in the cross-module test build.
func (m *MCPManager) HoldSTDIOReapForTest(id string) (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner := m.stdioOwners[id]
	if owner == nil || !owner.installed || owner.child == nil {
		return nil, fmt.Errorf("no installed STDIO child for test ID %q", id)
	}
	wrapper := &stdioReapGate{stdioProcess: owner.child}
	owner.child = wrapper
	return func() { wrapper.released.Store(true) }, nil
}

type stdioReapGate struct {
	stdioProcess
	released atomic.Bool
}

func (g *stdioReapGate) ProcessReaped() bool {
	return g.released.Load() && g.stdioProcess.ProcessReaped()
}
