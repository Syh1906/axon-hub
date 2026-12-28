package scheduler

import (
	"github.com/zhenzou/executors"
	"go.uber.org/fx"
)

var Module = fx.Module("scheduler",
	fx.Provide(func(exec executors.ScheduledExecutor, slot HandoffSlot) (*Scheduler, error) {
		s := New(exec)
		s.handoff = handoffSlot{name: string(slot), ownerFile: ownerPath}
		if _, err := s.handoff.active(); err != nil {
			return nil, err
		}
		return s, nil
	}),
	fx.Invoke(func(lc fx.Lifecycle, s *Scheduler) {
		lc.Append(fx.Hook{
			OnStop: s.Shutdown,
		})
	}),
)
