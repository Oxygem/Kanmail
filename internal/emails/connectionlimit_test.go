package emails

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type limitTestConn struct {
	mu     sync.Mutex
	closed int
}

func (c *limitTestConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed++
	return nil
}

func (c *limitTestConn) closes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func newLimitTestPool(regular, priority, background int) (*ConnectionPool[*limitTestConn], *fakeClock) {
	pool := NewConnectionPool(ConnectionPoolOptions{
		AccountName:           "test",
		Connections:           regular,
		PriorityConnections:   priority,
		BackgroundConnections: background,
		NetworkErrRetries:     3,
	}, func() *limitTestConn { return &limitTestConn{} })
	clock := &fakeClock{now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)}
	pool.now = clock.Now
	pool.sleep = func(context.Context, time.Duration) error { return nil }
	return pool, clock
}

func sizes(pool *ConnectionPool[*limitTestConn]) [3]int {
	return [3]int{
		pool.activeConnections(pool.pool),
		pool.activeConnections(pool.priorityPool),
		pool.activeConnections(pool.backgroundPool),
	}
}

func TestConnectionLimitShrinksLargestPoolAndClosesIdleConnection(t *testing.T) {
	pool, _ := newLimitTestPool(3, 2, 1)

	pool.noteConnectionLimit(context.Background(), errors.New("too many"))

	assert.Equal(t, [3]int{2, 2, 1}, sizes(pool))
	assert.Len(t, pool.pool, 2)
}

func TestConnectionLimitDropsOncePerBurst(t *testing.T) {
	pool, clock := newLimitTestPool(3, 2, 1)

	for range 5 {
		pool.noteConnectionLimit(context.Background(), errors.New("too many"))
	}
	assert.Equal(t, [3]int{2, 2, 1}, sizes(pool))

	clock.Advance(connectionLimitDropEvery)
	pool.noteConnectionLimit(context.Background(), errors.New("too many"))
	assert.Equal(t, [3]int{2, 1, 1}, sizes(pool))
}

func TestConnectionLimitKeepsFloor(t *testing.T) {
	pool, clock := newLimitTestPool(2, 1, 1)

	for range 10 {
		pool.noteConnectionLimit(context.Background(), errors.New("too many"))
		clock.Advance(time.Minute)
	}

	// Priority work falls back to the regular pool, so only it can go to zero
	assert.Equal(t, [3]int{1, 0, 1}, sizes(pool))
}

func TestConnectionLimitInUseConnectionIsClosedOnRelease(t *testing.T) {
	pool, _ := newLimitTestPool(2, 1, 1)

	held := make([]*limitTestConn, 0, 2)
	for range 2 {
		held = append(held, <-pool.pool)
	}

	pool.noteConnectionLimit(context.Background(), errors.New("too many"))
	assert.Equal(t, [3]int{1, 1, 1}, sizes(pool))
	assert.Empty(t, pool.pool)

	pool.release(pool.pool, held[0])
	assert.Equal(t, 1, held[0].closes())
	assert.Empty(t, pool.pool)

	pool.release(pool.pool, held[1])
	assert.Zero(t, held[1].closes())
	assert.Len(t, pool.pool, 1)
}

func TestConnectionLimitRecoversOneSlotAtATime(t *testing.T) {
	pool, clock := newLimitTestPool(3, 2, 1)
	pool.noteConnectionLimit(context.Background(), errors.New("too many"))
	clock.Advance(connectionLimitDropEvery)
	pool.noteConnectionLimit(context.Background(), errors.New("too many"))
	require.Equal(t, [3]int{2, 1, 1}, sizes(pool))

	clock.Advance(connectionLimitRecoverEvery - time.Second)
	require.NoError(t, pool.available())
	assert.Equal(t, [3]int{2, 1, 1}, sizes(pool))

	clock.Advance(time.Second)
	require.NoError(t, pool.available())
	assert.Equal(t, [3]int{3, 1, 1}, sizes(pool))

	// The next one waits another full interval
	require.NoError(t, pool.available())
	assert.Equal(t, [3]int{3, 1, 1}, sizes(pool))
	clock.Advance(connectionLimitRecoverEvery)
	require.NoError(t, pool.available())
	assert.Equal(t, [3]int{3, 2, 1}, sizes(pool))
	assert.Len(t, pool.pool, 3)
}

func TestConnectionLimitAnotherErrorDelaysRecovery(t *testing.T) {
	pool, clock := newLimitTestPool(3, 2, 1)
	pool.noteConnectionLimit(context.Background(), errors.New("too many"))

	clock.Advance(connectionLimitRecoverEvery - time.Second)
	pool.noteConnectionLimit(context.Background(), errors.New("too many"))
	clock.Advance(time.Second)
	require.NoError(t, pool.available())

	assert.Equal(t, [3]int{2, 1, 1}, sizes(pool))
}

func TestConnectionLimitRetryLoopShrinksThenRetries(t *testing.T) {
	pool, _ := newLimitTestPool(3, 2, 1)
	conn := <-pool.pool
	defer pool.release(pool.pool, conn)

	limitErr := fmt.Errorf("failed imap password login: %w", errors.New("NO [ALERT] Too many simultaneous connections"))
	calls := 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := pool.retryLoop(ctx, conn, func(*limitTestConn) error {
		calls++
		if calls == 1 {
			return limitErr
		}
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Equal(t, [3]int{2, 2, 1}, sizes(pool))
}

func TestConnectionLimitCloseConnectionsClosesParked(t *testing.T) {
	pool, _ := newLimitTestPool(3, 2, 1)
	pool.noteConnectionLimit(context.Background(), errors.New("too many"))
	parked := pool.slots[pool.pool].parked
	require.Len(t, parked, 1)

	pool.CloseConnections(context.Background())

	assert.Equal(t, 1, parked[0].closes())
}
