package scheduler

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/zhenzou/executors"

	"github.com/looplj/axonhub/internal/log"
)

type Scheduler struct {
	executor executors.ScheduledExecutor
	tasks    map[string]*task
	mu       sync.RWMutex
	handoff  handoffSlot
	draining bool
	running  int
	idle     chan struct{}
}

func New(exec executors.ScheduledExecutor) *Scheduler {
	return &Scheduler{
		executor: exec,
		tasks:    make(map[string]*task),
	}
}

// Register schedules a task and starts its cron. Returns an error if a task
// with the same name already exists.
func (s *Scheduler) Register(ctx context.Context, spec TaskSpec, fn func(ctx context.Context)) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.draining {
		return fmt.Errorf("scheduler is draining")
	}

	if _, exists := s.tasks[spec.Name]; exists {
		return fmt.Errorf("task %q already registered", spec.Name)
	}

	t := &task{spec: spec, fn: fn}
	if err := s.schedule(ctx, t); err != nil {
		return fmt.Errorf("register task %q: %w", spec.Name, err)
	}

	s.tasks[spec.Name] = t

	if spec.FixRate > 0 {
		log.Info(ctx, "scheduler: registered task",
			log.String("name", spec.Name),
			log.Duration("fix_rate", spec.FixRate),
		)
	} else {
		log.Info(ctx, "scheduler: registered task",
			log.String("name", spec.Name),
			log.String("cron", spec.CronExpr),
			log.String("timezone", spec.Timezone),
		)
	}

	return nil
}

// Reschedule cancels the existing cron for the named task and re-creates it
// with the new spec. Use this when configuration changes (timezone, cron expr).
func (s *Scheduler) Reschedule(ctx context.Context, name string, newSpec TaskSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.draining {
		return fmt.Errorf("scheduler is draining")
	}

	t, exists := s.tasks[name]
	if !exists {
		return fmt.Errorf("task %q not found", name)
	}

	if t.cancelFunc != nil {
		t.cancelFunc()
		t.cancelFunc = nil
	}

	t.spec = newSpec
	if err := s.schedule(ctx, t); err != nil {
		return fmt.Errorf("reschedule task %q: %w", name, err)
	}

	if newSpec.FixRate > 0 {
		log.Info(ctx, "scheduler: rescheduled task",
			log.String("name", name),
			log.Duration("fix_rate", newSpec.FixRate),
		)
	} else {
		log.Info(ctx, "scheduler: rescheduled task",
			log.String("name", name),
			log.String("cron", newSpec.CronExpr),
			log.String("timezone", newSpec.Timezone),
		)
	}

	return nil
}

// Unregister cancels and removes a task by name. No-op if not found.
func (s *Scheduler) Unregister(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t, exists := s.tasks[name]
	if !exists {
		return
	}

	if t.cancelFunc != nil {
		t.cancelFunc()
	}

	delete(s.tasks, name)
}

// List returns a snapshot of all registered tasks and their runtime state.
func (s *Scheduler) List() []TaskInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make([]TaskInfo, 0, len(s.tasks))
	for _, t := range s.tasks {
		t.mu.Lock()
		result = append(result, TaskInfo{
			Spec:      t.spec,
			LastRunAt: t.lastRunAt,
			LastError: t.lastError,
		})
		t.mu.Unlock()
	}

	return result
}

// BeginDrain rejects callbacks that have not yet entered, including callbacks
// already queued in the executor. Running callbacks keep their own contexts.
func (s *Scheduler) BeginDrain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.draining {
		s.draining = true
		if s.running > 0 {
			s.idle = make(chan struct{})
		}
	}
}

// Shutdown stops timers and, during a handoff, waits for entered callbacks before
// their database and executor dependencies can close. Single-instance shutdown
// retains its fast return. The caller still owns the executor.
func (s *Scheduler) Shutdown(ctx context.Context) error {
	s.BeginDrain()
	s.mu.Lock()
	for _, t := range s.tasks {
		if t.cancelFunc != nil {
			t.cancelFunc()
			t.cancelFunc = nil
		}
	}
	idle := s.idle
	wait := s.handoff.name != "" && s.running > 0
	s.mu.Unlock()
	if !wait {
		return nil
	}
	select {
	case <-idle:
		return nil
	default:
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("scheduler shutdown: waiting for running tasks: %w", ctx.Err())
	}
}

func (s *Scheduler) schedule(ctx context.Context, t *task) error {
	// Reschedule replaces spec while callbacks from the old timer can still run.
	name, perInstance := t.spec.Name, t.spec.PerInstance
	wrapped := func(ctx context.Context) {
		s.mu.Lock()
		if s.draining {
			s.mu.Unlock()
			return
		}
		s.running++
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.running--
			if s.running == 0 && s.idle != nil {
				close(s.idle)
			}
		}()
		if !perInstance && !s.handoff.ownsTasks(ctx) {
			return
		}
		t.mu.Lock()
		t.lastRunAt = time.Now()
		t.lastError = ""
		t.mu.Unlock()

		func() {
			defer func() {
				if r := recover(); r != nil {
					t.mu.Lock()
					t.lastError = fmt.Sprintf("panic: %v", r)
					t.mu.Unlock()
					log.Error(ctx, "scheduler: task panicked",
						log.String("name", name),
						log.Any("panic", r),
					)
				}
			}()

			t.fn(ctx)
		}()
	}

	var cancelFunc context.CancelFunc
	var err error

	if t.spec.FixRate > 0 {
		cancelFunc, err = s.executor.ScheduleFuncAtFixRate(wrapped, t.spec.FixRate)
	} else {
		tz := t.spec.Timezone
		if tz == "" {
			tz = "UTC"
		}
		cancelFunc, err = s.executor.ScheduleFuncAtCronRate(
			wrapped,
			executors.CRONRule{Expr: t.spec.CronExpr, Timezone: tz},
		)
	}

	if err != nil {
		return err
	}

	t.cancelFunc = cancelFunc
	return nil
}
