package scheduler

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"

	"github.com/looplj/axonhub/internal/log"
)

// HandoffSlot is a process setting, never changed by a live config reload.
type HandoffSlot string

const ownerPath = "/run/axonhub-handoff/owner"

func (slot HandoffSlot) Validate() error {
	if slot != "" && slot != "blue" && slot != "green" {
		return fmt.Errorf("AXONHUB_HANDOFF_SLOT must be blue or green")
	}
	return nil
}

func (slot HandoffSlot) CheckOwner() error {
	h := handoffSlot{name: string(slot), ownerFile: ownerPath}
	_, err := h.active()
	return err
}

// The deployer switches this file atomically only after the old process exits.
// Mount the directory, not the file: a bind-mounted file pins the old inode.
type handoffSlot struct {
	name       string
	ownerFile  string
	unreadable atomic.Bool
}

func (h *handoffSlot) active() (bool, error) {
	if h.name == "" {
		return true, nil
	}
	data, err := os.ReadFile(h.ownerFile)
	if err != nil {
		return false, fmt.Errorf("read handoff owner: %w", err)
	}
	owner := strings.TrimSpace(string(data))
	if owner != "blue" && owner != "green" {
		return false, fmt.Errorf("handoff owner must be blue or green")
	}
	return owner == h.name, nil
}

// Startup requires a readable owner. Losing it later pauses shared work,
// without stopping the serving process or logging on every timer tick.
func (h *handoffSlot) ownsTasks(ctx context.Context) bool {
	active, err := h.active()
	if err != nil {
		if !h.unreadable.Swap(true) {
			log.Error(ctx, "suspending shared scheduled work until the handoff owner is readable", log.Cause(err))
		}
	} else if h.unreadable.Load() && h.unreadable.Swap(false) {
		log.Info(ctx, "handoff owner readable again", log.String("slot", h.name), log.Bool("active", active))
	}
	return active
}

// OwnsStartupCleanup keeps a replacement from canceling unmetered requests
// still running in the previous process. Promotion must not run it retroactively.
func (s *Scheduler) OwnsStartupCleanup(ctx context.Context) bool {
	return s.handoff.ownsTasks(ctx)
}
