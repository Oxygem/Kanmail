package emails

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"github.com/oxygem/kanmail/internal/util"
)

const (
	// A burst of parallel logins all fail together when the server is full, so
	// only one slot is given up per window rather than one per failure.
	connectionLimitDropEvery = 10 * time.Second
	// A slot is handed back this long after the last limit error or the last
	// restore, so a server that stays full settles at a size it tolerates while
	// one that was only briefly full gets its full budget back.
	connectionLimitRecoverEvery = 10 * time.Minute
)

// connectionSlots tracks how many of a channel's connections have been given up
// because the server said it had too many.
type connectionSlots[T connection] struct {
	ch    chan T
	total int
	floor int
	// Slots to give up the next time a connection is returned, because none was
	// idle to give up straight away
	pending int
	parked  []T
}

func (s *connectionSlots[T]) active() int {
	return s.total - len(s.parked) - s.pending
}

func (c *ConnectionPool[T]) initSlots(ch chan T, total, floor int) {
	if c.slots == nil {
		c.slots = make(map[chan T]*connectionSlots[T])
	}
	c.slots[ch] = &connectionSlots[T]{ch: ch, total: total, floor: floor}
	c.slotOrder = append(c.slotOrder, ch)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// noteIfConnectionLimit shrinks the pool if err is the server refusing a
// connection for being over its limit, reporting whether it was.
func (c *ConnectionPool[T]) noteIfConnectionLimit(ctx context.Context, err error) bool {
	if !util.IsTooManyConnections(err) {
		return false
	}
	c.noteConnectionLimit(ctx, err)
	return true
}

// noteConnectionLimit reacts to the server refusing a connection for being over
// its simultaneous connection limit: it shrinks the pool by one connection so we
// stop asking for more than the server allows. Connections are closed, not just
// withheld, because the ones we hold are what count against the limit.
func (c *ConnectionPool[T]) noteConnectionLimit(ctx context.Context, cause error) {
	var toClose []T

	c.idleMu.Lock()
	now := c.now()
	if c.closed || (!c.lastDrop.IsZero() && now.Sub(c.lastDrop) < connectionLimitDropEvery) {
		c.lastLimit = now
		c.idleMu.Unlock()
		return
	}
	c.lastLimit = now

	var target *connectionSlots[T]
	// Priority work can fall back to the regular pool, so it is given up first on ties
	for _, ch := range c.slotOrder {
		s := c.slots[ch]
		if s.active() > s.floor && (target == nil || s.active() > target.active()) {
			target = s
		}
	}
	if target == nil {
		c.idleMu.Unlock()
		return
	}
	c.lastDrop = now

	select {
	case conn := <-target.ch:
		target.parked = append(target.parked, conn)
		toClose = append(toClose, conn)
	default:
		target.pending++
	}
	var lease *idleLease
	if target.ch == c.pool && target.pending > 0 && len(c.idleLeases) > 0 {
		lease = c.idleLeases[0]
		c.idleLeases = c.idleLeases[1:]
	}
	regular, priority, background := c.activeLocked(c.pool), c.activeLocked(c.priorityPool), c.activeLocked(c.backgroundPool)
	c.idleMu.Unlock()

	if lease != nil {
		lease.signal()
	}
	for _, conn := range toClose {
		conn.Close()
	}
	zerolog.Ctx(ctx).Warn().Err(cause).
		Str("account", c.accountName).
		Int("regular", regular).
		Int("priority", priority).
		Int("background", background).
		Msg("Server connection limit hit, reduced connection pool")
}

func (c *ConnectionPool[T]) activeConnections(ch chan T) int {
	c.idleMu.Lock()
	defer c.idleMu.Unlock()
	return c.activeLocked(ch)
}

// activeLocked is activeConnections with idleMu already held.
func (c *ConnectionPool[T]) activeLocked(ch chan T) int {
	if s, ok := c.slots[ch]; ok {
		return s.active()
	}
	return 0
}

// restoreConnections hands back one given-up connection once the server has
// gone long enough without complaining.
func (c *ConnectionPool[T]) restoreConnections() {
	c.idleMu.Lock()
	defer c.idleMu.Unlock()
	if c.closed || c.lastLimit.IsZero() {
		return
	}
	now := c.now()
	if now.Sub(c.lastLimit) < connectionLimitRecoverEvery || now.Sub(c.lastRestore) < connectionLimitRecoverEvery {
		return
	}
	for i := len(c.slotOrder) - 1; i >= 0; i-- {
		s := c.slots[c.slotOrder[i]]
		switch {
		case s.pending > 0:
			s.pending--
		case len(s.parked) > 0:
			conn := s.parked[len(s.parked)-1]
			s.parked = s.parked[:len(s.parked)-1]
			s.ch <- conn
		default:
			continue
		}
		c.lastRestore = now
		return
	}
}

// parkOnRelease reports whether a returning connection should be given up
// rather than returned to its channel. Called with idleMu held.
func (c *ConnectionPool[T]) parkOnRelease(ch chan T, conn T) bool {
	s, ok := c.slots[ch]
	if !ok || s.pending == 0 {
		return false
	}
	s.pending--
	s.parked = append(s.parked, conn)
	return true
}
