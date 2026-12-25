package codemode

import (
	"context"
	"sync"
	"time"
)

// scriptClock is a script's context: it ends as its parent does, or with
// context.DeadlineExceeded once the script has run for its timeout, not
// counting the time it was paused.
type scriptClock struct {
	context.Context
	done chan struct{}

	mu     sync.Mutex
	err    error
	timer  *time.Timer
	since  time.Time     // when timer was last set going
	left   time.Duration // the timeout still to run then
	paused int           // how many calls hold it stopped
}

// withClock returns parent bounded by timeout, for PauseTimeout to pause.
// stop releases it.
func withClock(parent context.Context, timeout time.Duration) (ctx context.Context, stop func()) {
	c := &scriptClock{Context: parent, done: make(chan struct{}), left: timeout, since: time.Now()}
	c.mu.Lock()
	c.timer = time.AfterFunc(timeout, c.expire)
	c.mu.Unlock()
	// Only now: a parent that has ended already ends the clock at once, and
	// that stops the timer.
	unhook := context.AfterFunc(parent, func() { c.end(parent.Err()) })
	return c, func() {
		unhook()
		c.end(context.Canceled)
	}
}

func (c *scriptClock) end(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endLocked(err)
}

func (c *scriptClock) endLocked(err error) {
	if c.err == nil {
		c.err = err
		c.timer.Stop()
		close(c.done)
	}
}

// expire is the timer's. One that fired just as the clock was paused, or
// before it was set again, is not the timeout.
func (c *scriptClock) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused == 0 && time.Since(c.since) >= c.left {
		c.endLocked(context.DeadlineExceeded)
	}
}

func (c *scriptClock) Done() <-chan struct{} { return c.done }

func (c *scriptClock) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

type clockKey struct{}

func (c *scriptClock) Value(key any) any {
	if key == (clockKey{}) {
		return c
	}
	return c.Context.Value(key)
}

func (c *scriptClock) pause() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused++; c.paused == 1 {
		c.timer.Stop()
		c.left -= time.Since(c.since)
	}
}

func (c *scriptClock) resume() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused--; c.paused == 0 && c.err == nil {
		c.since = time.Now()
		c.timer.Reset(max(0, c.left))
	}
}

// PauseTimeout stops the clock of the script that made the call ctx is
// for, until resume is called: for a tool that waits on a person, whose
// time is not the script's. Outside a script, or in one without a timeout,
// it does nothing.
func PauseTimeout(ctx context.Context) (resume func()) {
	c, _ := ctx.Value(clockKey{}).(*scriptClock)
	if c == nil {
		return func() {}
	}
	c.pause()
	return sync.OnceFunc(c.resume)
}
