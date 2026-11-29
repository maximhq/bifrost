package mcp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/mark3labs/mcp-go/client/transport"
)

// ErrSTDIOUnreaped means the SDK has not confirmed that it joined Wait.
// An ID remains reserved, even after its client entry is removed.
var ErrSTDIOUnreaped = errors.New("STDIO child termination is unconfirmed")

// ErrSTDIOBusy means a same-ID dial or retirement is still in progress.
var ErrSTDIOBusy = errors.New("STDIO child dial or retirement in progress")

// ErrSTDIOOperationInProgress means an exclusive runtime operation owns the ID.
// Unlike ErrSTDIOBusy, no STDIO slot check was made by this operation.
var ErrSTDIOOperationInProgress = errors.New("MCP client runtime operation in progress")

// ErrSTDIOChangeCommitted marks a disable or removal that took effect even
// though the child's termination is still unconfirmed. Refused operations
// (enable, add, reconnect) must not be mistaken for a committed change.
var ErrSTDIOChangeCommitted = errors.New("STDIO client change committed")

type stdioProcess interface {
	Close() error
	ProcessReaped() bool
}

// stdioChild serializes Close with Start only, never with a protocol call or
// hook. Once Close claims the transport no late Start can spawn a process.
// The SDK owns stdin EOF, escalation, and the sole OS Wait.
type stdioChild struct {
	*transport.Stdio
	mu               sync.Mutex
	started, closing bool
	noProcess        atomic.Bool // Close excluded Start and there is no child to reap
	closeOnce        sync.Once
	closeErr         error
}

func (c *stdioChild) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return transport.ErrTransportClosed
	}
	if err := c.Stdio.Start(ctx); err != nil {
		return err
	}
	c.started = true
	return nil
}

func (c *stdioChild) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closing = true
		if !c.started {
			c.noProcess.Store(true)
		}
		c.mu.Unlock()
		c.closeErr = c.Stdio.Close()
	})
	return c.closeErr
}

func (c *stdioChild) ProcessReaped() bool {
	return c.noProcess.Load() || c.Stdio.ProcessReaped()
}

// One slot per ID under m.mu. Taking over a slot installs a new identity so
// an old dial or retirement cannot publish a child or release our reservation.
// An idle slot (no flags) records an unconfirmed child detached from runtime.
type stdioOwner struct {
	child               stdioProcess
	dialCancel          context.CancelFunc
	installed, retiring bool
}

func (m *MCPManager) closeSTDIOChild(child stdioProcess, name string) error {
	if child == nil {
		return nil
	}
	err := child.Close()
	if !child.ProcessReaped() {
		return fmt.Errorf("MCP client %q: %w", name, errors.Join(ErrSTDIOUnreaped, err))
	}
	if err != nil {
		m.logger.Warn("%s STDIO close for MCP client '%s' (child reaped): %v", MCPLogPrefix, name, err)
	}
	return nil
}

// readySTDIOSlotLocked is the gate for a new or re-enabled ID. This is only an
// atomic read of reap evidence, never a wait, and does not gate other IDs.
func (m *MCPManager) readySTDIOSlotLocked(id, name string) error {
	owner := m.stdioOwners[id]
	switch {
	case owner == nil:
		return nil
	case owner.dialCancel != nil || owner.retiring || owner.installed:
		return fmt.Errorf("MCP client %q: %w", name, ErrSTDIOBusy)
	case owner.child != nil && !owner.child.ProcessReaped():
		return fmt.Errorf("MCP client %q: %w", name, ErrSTDIOUnreaped)
	default:
		delete(m.stdioOwners, id)
		return nil
	}
}

// retireSTDIO takes over a pending, installed, or already retiring child. A
// DB-first removal can always detach it: there is no busy rejection after the
// row has been deleted. A synchronous Close joins the existing close, not the
// dial or any plugin hook. Call under m.mu and finish outside it.
func (m *MCPManager) retireSTDIO(id string, entry *clientConn) *stdioOwner {
	old := m.stdioOwners[id]
	if old == nil {
		return nil
	}
	if old.dialCancel != nil {
		old.dialCancel()
	}
	if entry != nil {
		if entry.CancelFunc != nil {
			entry.CancelFunc()
		}
		entry.Conn, entry.CancelFunc = nil, nil
		entry.ConnGeneration++
	}
	retiring := &stdioOwner{child: old.child, retiring: true}
	m.stdioOwners[id] = retiring
	return retiring
}

func (m *MCPManager) finishSTDIORetirement(id, name string, owner *stdioOwner) error {
	if owner == nil {
		return nil
	}
	err := m.closeSTDIOChild(owner.child, name)
	m.mu.Lock()
	if m.stdioOwners[id] == owner {
		if err == nil {
			delete(m.stdioOwners, id)
		} else {
			owner.retiring = false
		}
	}
	m.mu.Unlock()
	return err
}

// abortSTDIODial only retires its own slot; removal, disable and cleanup can
// revoke ownership even while a hook is stalled. No hook is joined here.
func (m *MCPManager) abortSTDIODial(id, name string, owner *stdioOwner) error {
	m.mu.Lock()
	if m.stdioOwners[id] != owner {
		m.mu.Unlock()
		return nil
	}
	retiring := m.retireSTDIO(id, nil)
	m.mu.Unlock()
	return m.finishSTDIORetirement(id, name, retiring)
}
