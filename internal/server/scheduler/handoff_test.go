package scheduler

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHandoffOnlyOneSlotOwnsSharedWork(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "owner")
	blue := &Scheduler{handoff: handoffSlot{name: "blue", ownerFile: path}}
	green := &Scheduler{handoff: handoffSlot{name: "green", ownerFile: path}}
	ctx := t.Context()
	require.True(t, new(Scheduler).OwnsStartupCleanup(ctx))
	_, err := green.handoff.active()
	require.ErrorIs(t, err, os.ErrNotExist)
	for _, slot := range []string{"blue", "green", "invalid"} {
		tmp := filepath.Join(dir, "owner.next")
		require.NoError(t, os.WriteFile(tmp, []byte(slot+"\n"), 0o600))
		require.NoError(t, os.Rename(tmp, path))
		require.Equal(t, slot == "blue", blue.OwnsStartupCleanup(ctx))
		require.Equal(t, slot == "green", green.handoff.ownsTasks(ctx))
	}
	require.NoError(t, os.WriteFile(path, []byte("green\n"), 0o600))
	require.True(t, green.handoff.ownsTasks(ctx), "a repaired owner must resume work without restart")
}
