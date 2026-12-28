package lifecycle

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestManagerDrainPreservesAdmittedHandlersAndAccounting(t *testing.T) {
	manager := New()
	release := manager.TrackHandler()
	require.NotNil(t, release)
	manager.BeginDrain()
	require.ErrorIs(t, manager.DrainContext().Err(), context.Canceled)
	require.NoError(t, manager.Context().Err(), "draining must not cancel accepted generations")
	require.Nil(t, manager.TrackHandler())
	finish := manager.TrackDetached()
	require.NotNil(t, finish, "accepted handlers may still detach accounting during draining")
	waiting, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, manager.WaitHandlers(waiting), context.Canceled)
	require.ErrorIs(t, manager.WaitDetached(waiting), context.Canceled)
	release()
	finish()
	require.NoError(t, manager.WaitHandlers(waiting), "already released handlers do not consume the cleanup budget")
	require.NoError(t, manager.WaitDetached(waiting))
	cause := errors.New("forced shutdown")
	manager.Shutdown(cause)
	require.ErrorIs(t, context.Cause(manager.Context()), cause)
	require.Nil(t, manager.TrackDetached())
}

func TestManagerDrainSealsConcurrentUpgradeRegistrations(t *testing.T) {
	manager := New()
	start := make(chan struct{})
	releases := make(chan func(), 64)
	var workers sync.WaitGroup
	for range cap(releases) {
		workers.Go(func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("registration panic: %v", p)
				}
			}()
			<-start
			if release := manager.TrackHandler(); release != nil {
				releases <- release
			}
		})
	}
	close(start)
	manager.BeginDrain()
	workers.Wait()
	close(releases)
	for release := range releases {
		release()
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, manager.WaitHandlers(ctx))
	require.Nil(t, manager.TrackHandler(), "no upgrade can escape the sealed handler barrier")
}
