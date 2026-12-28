package main

import (
	"context"
	"sync"
	"time"
)

type reportPriority uint8

const (
	reportPriorityInteractive reportPriority = iota
	reportPriorityCollector
	reportPriorityImport
	reportPriorityReconcile
)

type reportCoordinator struct {
	mu       sync.Mutex
	inFlight *reportCall
	queued   []*reportCall
	closed   bool
}

type reportCall struct {
	done     chan struct{}
	scope    string
	priority reportPriority
	timeout  time.Duration
	run      func(context.Context) (any, error)
	result   any
	err      error
	cancel   context.CancelFunc
	waiters  int
	finished bool
	queued   bool
}

func newReportCoordinator() *reportCoordinator {
	return &reportCoordinator{}
}

// run coalesces concurrent callers around one bounded tokscale process.
func (c *reportCoordinator) run(ctx context.Context, cmd resolvedCommand, runner runner) ([]sessionModelEntry, error) {
	return c.runScoped(ctx, cmd, "lifetime", runner)
}

// runScoped shares equal report scopes and serializes source processes.
func (c *reportCoordinator) runScoped(ctx context.Context, cmd resolvedCommand, scope string, runner runner, extraArgs ...string) ([]sessionModelEntry, error) {
	result, err := c.submit(ctx, reportPriorityInteractive, reportTimeout, scope, func(runCtx context.Context) (any, error) {
		return runSessionModels(runCtx, cmd, runner, extraArgs...)
	})
	if err != nil {
		return nil, err
	}
	entries, ok := result.([]sessionModelEntry)
	if !ok {
		return nil, context.Canceled
	}
	return entries, nil
}

func (c *reportCoordinator) runProcess(ctx context.Context, priority reportPriority, timeout time.Duration, runner runner, name string, args ...string) ([]byte, error) {
	result, err := c.submit(ctx, priority, timeout, "", func(runCtx context.Context) (any, error) {
		return runner(runCtx, name, args...)
	})
	if err != nil {
		return nil, err
	}
	output, ok := result.([]byte)
	if !ok {
		return nil, context.Canceled
	}
	return output, nil
}

func (c *reportCoordinator) submit(ctx context.Context, priority reportPriority, timeout time.Duration, scope string, run func(context.Context) (any, error)) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, context.Canceled
	}
	if scope != "" {
		if call := c.findScopeLocked(scope); call != nil && call.waiters > 0 {
			call.waiters++
			c.mu.Unlock()
			return c.wait(ctx, call)
		}
	}
	call := &reportCall{
		done:     make(chan struct{}),
		scope:    scope,
		priority: priority,
		timeout:  timeout,
		run:      run,
		waiters:  1,
		queued:   true,
	}
	c.queued = append(c.queued, call)
	c.startNextLocked()
	c.mu.Unlock()
	return c.wait(ctx, call)
}

// enqueueDetached keeps background work ordered with synchronous callers while
// letting request handlers return a pending response immediately.
func (c *reportCoordinator) enqueueDetached(priority reportPriority, timeout time.Duration, scope string, run func(context.Context) (any, error)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return context.Canceled
	}
	if scope != "" && c.findScopeLocked(scope) != nil {
		return nil
	}
	call := &reportCall{
		done: make(chan struct{}), scope: scope, priority: priority, timeout: timeout,
		run: run, queued: true,
	}
	c.queued = append(c.queued, call)
	c.startNextLocked()
	return nil
}

func (c *reportCoordinator) findScopeLocked(scope string) *reportCall {
	if c.inFlight != nil && c.inFlight.scope == scope {
		return c.inFlight
	}
	for _, call := range c.queued {
		if call.scope == scope {
			return call
		}
	}
	return nil
}

func (c *reportCoordinator) hasScope(scope string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	call := c.findScopeLocked(scope)
	return call != nil && !call.finished
}

func (c *reportCoordinator) startNextLocked() {
	if c.closed || c.inFlight != nil || len(c.queued) == 0 {
		return
	}
	selected := 0
	for index := 1; index < len(c.queued); index++ {
		if c.queued[index].priority < c.queued[selected].priority {
			selected = index
		}
	}
	call := c.queued[selected]
	c.queued = append(c.queued[:selected], c.queued[selected+1:]...)
	call.queued = false
	var runCtx context.Context
	var cancel context.CancelFunc
	if call.timeout < 0 {
		// Import has a per-operation watchdog and bounded reader calls.
		runCtx, cancel = context.WithCancel(context.Background())
	} else {
		runCtx, cancel = context.WithTimeout(context.Background(), call.timeout)
	}
	call.cancel = cancel
	c.inFlight = call
	go c.execute(call, runCtx)
}

func (c *reportCoordinator) execute(call *reportCall, runCtx context.Context) {
	call.result, call.err = call.run(runCtx)
	call.cancel()
	c.mu.Lock()
	call.finished = true
	if c.inFlight == call {
		c.inFlight = nil
	}
	close(call.done)
	c.startNextLocked()
	c.mu.Unlock()
}

func (c *reportCoordinator) wait(ctx context.Context, call *reportCall) (any, error) {
	select {
	case <-call.done:
		return call.result, call.err
	case <-ctx.Done():
		c.mu.Lock()
		if call.finished {
			c.mu.Unlock()
			return call.result, call.err
		}
		if call.waiters > 0 {
			call.waiters--
		}
		if call.waiters == 0 {
			if call.queued {
				c.removeQueuedLocked(call)
				call.err = ctx.Err()
				call.finished = true
				close(call.done)
			} else if call.cancel != nil {
				call.cancel()
			}
		}
		c.mu.Unlock()
		if call.timeout < 0 {
			<-call.done
		}
		return nil, ctx.Err()
	}
}

func (c *reportCoordinator) removeQueuedLocked(call *reportCall) {
	for index, queued := range c.queued {
		if queued == call {
			c.queued = append(c.queued[:index], c.queued[index+1:]...)
			return
		}
	}
}

// Close cancels active work and rejects queued work before the process exits.
func (c *reportCoordinator) Close() {
	c.mu.Lock()
	c.closed = true
	call := c.inFlight
	if call != nil {
		call.cancel()
	}
	for _, queued := range c.queued {
		queued.err = context.Canceled
		queued.finished = true
		close(queued.done)
	}
	c.queued = nil
	c.mu.Unlock()
	if call == nil {
		return
	}
	timer := time.NewTimer(reportShutdownWait)
	defer timer.Stop()
	select {
	case <-call.done:
	case <-timer.C:
	}
}
