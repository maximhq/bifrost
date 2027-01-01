// Package dbcredentials keeps the login of a database pool current when its username or password
// is a vault reference, so the pool follows a rotation without being reopened.
package dbcredentials

import (
	"context"
	"database/sql/driver"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	// resolveInterval is how often a pool in use looks up its references again.
	resolveInterval = 2 * time.Second
	// refreshCooldown is the minimum time between two backend fetches one pool asks for, so a
	// login that stays refused does not turn every connection attempt into a vault call.
	refreshCooldown = 5 * time.Second
	// probeInterval is how often a new pair the server has not accepted yet is tried again.
	probeInterval = 15 * time.Second
	// vaultTimeout bounds one vault lookup or refresh.
	vaultTimeout = 5 * time.Second
	// probeTimeout bounds the login that verifies a new pair.
	probeTimeout = 10 * time.Second
)

// Pair is the username and password a connection logs in with.
type Pair struct {
	Username string
	Password string
}

// Dialer opens one connection logged in with pair.
type Dialer func(ctx context.Context, pair Pair) (driver.Conn, error)

// Credentials is the login of one pool. The pair always changes as a whole, and a failed vault
// lookup keeps the last one, so an unreachable vault never breaks a working pool.
type Credentials struct {
	username *schemas.SecretVar
	password *schemas.SecretVar
	refused  func(error) bool
	dial     Dialer

	current  atomic.Pointer[Pair]
	verified atomic.Pointer[Pair]

	// mu serializes vault lookups and guards the times below.
	mu          sync.Mutex
	nextResolve atomic.Int64
	nextRefresh time.Time
	nextProbe   time.Time
}

// New returns the credentials behind username and password, or nil when neither is a vault
// reference and the login can therefore never change. refused reports whether an error means the
// server rejected the login.
func New(username, password *schemas.SecretVar, refused func(error) bool, dial Dialer) *Credentials {
	if !username.IsFromVault() && !password.IsFromVault() {
		return nil
	}
	c := &Credentials{username: username, password: password, refused: refused, dial: dial}
	c.current.Store(&Pair{Username: username.GetValue(), Password: password.GetValue()})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resolve(context.Background())
	return c
}

// Connect opens a connection with the current pair. When the server refuses it, Connect tries the
// pair the vault holds now, then the last pair that worked, which the server still wants while a
// rotation has reached the vault but not the database. It returns the pair that was accepted.
func (c *Credentials) Connect(ctx context.Context) (driver.Conn, Pair, error) {
	c.resolveInBackground()
	pair := *c.current.Load()
	conn, err := c.login(ctx, pair)
	if err == nil || !c.refused(err) {
		return conn, pair, err
	}
	tried := pair
	if c.Refresh(ctx, pair) {
		tried = *c.current.Load()
		conn, retryErr := c.login(ctx, tried)
		if retryErr == nil || !c.refused(retryErr) {
			return conn, tried, retryErr
		}
	}
	if verified := c.verified.Load(); verified != nil && *verified != pair && *verified != tried {
		if conn, retryErr := c.dial(ctx, *verified); retryErr == nil {
			return conn, *verified, nil
		}
	}
	return nil, Pair{}, err
}

// Refresh fetches the pair from the vault's backend after the server refused rejected. It reports
// whether there is now a different pair to try.
func (c *Credentials) Refresh(ctx context.Context, rejected Pair) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if *c.current.Load() != rejected {
		return true
	}
	if schemas.VaultRefreshHook == nil || time.Now().Before(c.nextRefresh) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), vaultTimeout)
	defer cancel()
	var refs []string
	for _, v := range []*schemas.SecretVar{c.username, c.password} {
		if v.IsFromVault() {
			refs = append(refs, v.GetRawRef())
		}
	}
	err := schemas.VaultRefreshHook(ctx, refs...)
	c.nextRefresh = time.Now().Add(refreshCooldown)
	if err != nil {
		return false
	}
	c.resolve(ctx)
	return *c.current.Load() != rejected
}

// Refused reports whether err means the server rejected the login.
func (c *Credentials) Refused(err error) bool {
	return err != nil && c.refused(err)
}

// Stale reports whether a pooled connection logged in with pair should be replaced. It stays
// false until the server has accepted the new pair, so a rotation the database has not seen yet
// never empties the pool.
func (c *Credentials) Stale(pair Pair) bool {
	c.resolveInBackground()
	current := *c.current.Load()
	if current == pair {
		return false
	}
	verified := c.verified.Load()
	return verified != nil && *verified == current
}

// login dials with pair and records it as verified when the server accepts it.
func (c *Credentials) login(ctx context.Context, pair Pair) (driver.Conn, error) {
	conn, err := c.dial(ctx, pair)
	if err != nil {
		return nil, err
	}
	c.verified.Store(&pair)
	return conn, nil
}

// resolveInBackground looks the references up again when they are due, without making the caller
// wait for the vault, and verifies a pair that changed with one login.
func (c *Credentials) resolveInBackground() {
	if time.Now().UnixNano() < c.nextResolve.Load() || !c.mu.TryLock() {
		return
	}
	go func() {
		c.resolve(context.Background())
		current, verified := *c.current.Load(), c.verified.Load()
		probe := verified != nil && *verified != current && !time.Now().Before(c.nextProbe)
		if probe {
			c.nextProbe = time.Now().Add(probeInterval)
		}
		c.mu.Unlock()
		if !probe {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		defer cancel()
		if conn, err := c.login(ctx, current); err == nil {
			_ = conn.Close()
		}
	}()
}

// resolve looks both references up and replaces the pair only when every lookup succeeded. The
// caller holds mu.
func (c *Credentials) resolve(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, vaultTimeout)
	defer cancel()
	username, userErr := lookup(ctx, c.username)
	password, passwordErr := lookup(ctx, c.password)
	c.nextResolve.Store(time.Now().Add(resolveInterval).UnixNano())
	if userErr != nil || passwordErr != nil {
		return
	}
	if next := (Pair{Username: username, Password: password}); next != *c.current.Load() {
		c.current.Store(&next)
		c.nextProbe = time.Time{}
	}
}

// lookup returns the current value of v: the vault's for a vault reference, else the one v holds.
func lookup(ctx context.Context, v *schemas.SecretVar) (string, error) {
	if !v.IsFromVault() {
		return v.GetValue(), nil
	}
	if schemas.VaultResolveHook == nil {
		return "", fmt.Errorf("no vault is configured")
	}
	value := v.GetRawRef()
	if err := schemas.VaultResolveHook(ctx, &value); err != nil {
		return "", err
	}
	if value == "" {
		return "", fmt.Errorf("vault secret is empty")
	}
	return value, nil
}
