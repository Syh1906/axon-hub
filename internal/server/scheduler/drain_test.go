package scheduler

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zhenzou/executors"
)

type controlledScheduledCall struct {
	callback func(context.Context)
	canceled chan struct{}
}

type drainScheduledExecutor struct {
	executors.ScheduledExecutor
	mu    sync.Mutex
	calls []*controlledScheduledCall
}

func (e *drainScheduledExecutor) schedule(fn func(context.Context)) (executors.CancelFunc, error) {
	call := &controlledScheduledCall{callback: fn, canceled: make(chan struct{})}
	e.mu.Lock()
	e.calls = append(e.calls, call)
	e.mu.Unlock()
	return sync.OnceFunc(func() { close(call.canceled) }), nil
}

func (e *drainScheduledExecutor) ScheduleFuncAtFixRate(fn func(context.Context), _ time.Duration) (executors.CancelFunc, error) {
	return e.schedule(fn)
}

func (e *drainScheduledExecutor) ScheduleFuncAtCronRate(fn func(context.Context), _ executors.CRONRule) (executors.CancelFunc, error) {
	return e.schedule(fn)
}

func (e *drainScheduledExecutor) call(index int) *controlledScheduledCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[index]
}

func runDrainCallback(t *testing.T, fn func(context.Context)) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Errorf("scheduler callback panic: %v", recovered)
			}
		}()
		fn(context.Background())
	}()
	return done
}

func awaitDrainCallback(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scheduler callback did not return")
	}
}

func shutdownDrainScheduler(t *testing.T, s *Scheduler, ctx context.Context) <-chan error {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				result <- fmt.Errorf("scheduler shutdown panic: %v", recovered)
			}
		}()
		result <- s.Shutdown(ctx)
	}()
	return result
}

func TestSchedulerHandoffShutdownWaitsForEnteredTask(t *testing.T) {
	executor := new(drainScheduledExecutor)
	scheduler := New(executor)
	scheduler.handoff.name = "blue"
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var calls atomic.Int32
	require.NoError(t, scheduler.Register(t.Context(), TaskSpec{Name: "local", PerInstance: true, FixRate: time.Second}, func(ctx context.Context) {
		calls.Add(1)
		started <- ctx
		<-release
	}))
	timer := executor.call(0)
	running := runDrainCallback(t, timer.callback)
	var taskCtx context.Context
	select {
	case taskCtx = <-started:
	case <-time.After(time.Second):
		t.Fatal("scheduled task did not enter")
	}
	scheduler.BeginDrain()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stopped := shutdownDrainScheduler(t, scheduler, ctx)
	awaitDrainCallback(t, timer.canceled)
	select {
	case err := <-stopped:
		t.Fatalf("handoff shutdown returned before task completion: %v", err)
	default:
	}
	require.NoError(t, taskCtx.Err(), "graceful scheduler shutdown must not cancel entered callbacks")
	awaitDrainCallback(t, runDrainCallback(t, timer.callback))
	require.EqualValues(t, 1, calls.Load(), "a callback queued before timer cancellation must not enter after BeginDrain")
	require.ErrorContains(t, scheduler.Register(t.Context(), TaskSpec{Name: "late", FixRate: time.Second}, func(context.Context) {}), "draining")
	require.ErrorContains(t, scheduler.Reschedule(t.Context(), "local", TaskSpec{Name: "local", FixRate: time.Minute}), "draining")
	finish()
	awaitDrainCallback(t, running)
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("shutdown did not observe task completion")
	}
	require.NoError(t, scheduler.Shutdown(t.Context()))
}

func TestSchedulerHandoffShutdownReportsDeadlineWithoutReplaying(t *testing.T) {
	executor := new(drainScheduledExecutor)
	scheduler := New(executor)
	scheduler.handoff.name = "blue"
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var calls atomic.Int32
	require.NoError(t, scheduler.Register(t.Context(), TaskSpec{Name: "blocked", PerInstance: true, CronExpr: "* * * * *"}, func(context.Context) {
		calls.Add(1)
		started <- struct{}{}
		<-release
	}))
	timer := executor.call(0)
	running := runDrainCallback(t, timer.callback)
	awaitDrainCallback(t, started)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	err := scheduler.Shutdown(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "waiting for running tasks")
	awaitDrainCallback(t, timer.canceled)
	awaitDrainCallback(t, runDrainCallback(t, timer.callback))
	require.EqualValues(t, 1, calls.Load())
	finish()
	awaitDrainCallback(t, running)
	require.NoError(t, scheduler.Shutdown(ctx), "an already finished drain must not fail solely because its caller deadline expired")
}

func TestSchedulerSingleInstanceShutdownRemainsFast(t *testing.T) {
	executor := new(drainScheduledExecutor)
	scheduler := New(executor)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var calls atomic.Int32
	require.NoError(t, scheduler.Register(t.Context(), TaskSpec{Name: "single", FixRate: time.Second}, func(context.Context) {
		calls.Add(1)
		started <- struct{}{}
		<-release
	}))
	timer := executor.call(0)
	running := runDrainCallback(t, timer.callback)
	awaitDrainCallback(t, started)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	stopped := shutdownDrainScheduler(t, scheduler, canceled)
	select {
	case err := <-stopped:
		require.NoError(t, err, "single-instance shutdown does not gain a callback wait")
	case <-time.After(time.Second):
		t.Fatal("single-instance shutdown waited for a blocked callback")
	}
	awaitDrainCallback(t, timer.canceled)
	awaitDrainCallback(t, runDrainCallback(t, timer.callback))
	require.EqualValues(t, 1, calls.Load())
	finish()
	awaitDrainCallback(t, running)
}

func TestSchedulerRescheduleCapturesSharedAndPerInstancePolicy(t *testing.T) {
	executor := new(drainScheduledExecutor)
	scheduler := New(executor)
	scheduler.handoff.name = "blue"
	scheduler.handoff.ownerFile = filepath.Join(t.TempDir(), "owner")
	require.NoError(t, os.WriteFile(scheduler.handoff.ownerFile, []byte("green\n"), 0o600))
	var calls atomic.Int32
	shared := TaskSpec{Name: "changing", FixRate: time.Second}
	require.NoError(t, scheduler.Register(t.Context(), shared, func(context.Context) { calls.Add(1) }))
	firstShared := executor.call(0)
	local := shared
	local.PerInstance = true
	require.NoError(t, scheduler.Reschedule(t.Context(), shared.Name, local))
	awaitDrainCallback(t, firstShared.canceled)
	firstShared.callback(t.Context())
	require.Zero(t, calls.Load(), "an old shared callback must not inherit a rescheduled PerInstance exemption")
	perInstance := executor.call(1)
	perInstance.callback(t.Context())
	require.EqualValues(t, 1, calls.Load(), "local work runs on a non-owner slot")
	require.NoError(t, scheduler.Reschedule(t.Context(), shared.Name, shared))
	awaitDrainCallback(t, perInstance.canceled)
	perInstance.callback(t.Context())
	require.EqualValues(t, 2, calls.Load(), "a queued local callback retains its original policy after rescheduling")
	lastShared := executor.call(2)
	lastShared.callback(t.Context())
	require.EqualValues(t, 2, calls.Load(), "the non-owner must not run a newly shared task")
	require.NoError(t, os.WriteFile(scheduler.handoff.ownerFile, []byte("blue\n"), 0o600))
	lastShared.callback(t.Context())
	require.EqualValues(t, 3, calls.Load(), "the owner runs shared tasks")
	scheduler.BeginDrain()
	perInstance.callback(t.Context())
	lastShared.callback(t.Context())
	require.EqualValues(t, 3, calls.Load(), "draining blocks both local and shared queued callbacks")
	require.NoError(t, scheduler.Shutdown(t.Context()))
	awaitDrainCallback(t, lastShared.canceled)
}

func TestSchedulerRescheduleWhileCallbackPanicsReleasesDrain(t *testing.T) {
	executor := new(drainScheduledExecutor)
	scheduler := New(executor)
	scheduler.handoff.name = "blue"
	started := make(chan struct{})
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	spec := TaskSpec{Name: "original-name", PerInstance: true, FixRate: time.Second}
	require.NoError(t, scheduler.Register(t.Context(), spec, func(context.Context) {
		close(started)
		<-release
		panic("task fixture panic")
	}))
	running := runDrainCallback(t, executor.call(0).callback)
	awaitDrainCallback(t, started)
	spec.Name = "replacement-name"
	spec.PerInstance = false
	require.NoError(t, scheduler.Reschedule(t.Context(), "original-name", spec))
	scheduler.BeginDrain()
	finish()
	awaitDrainCallback(t, running)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, scheduler.Shutdown(ctx), "panic recovery must release the active callback count")
	info := scheduler.List()
	require.Len(t, info, 1)
	require.Equal(t, "panic: task fixture panic", info[0].LastError)
}
