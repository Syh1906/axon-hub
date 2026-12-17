package gc

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/server/biz"
)

type CleanupTaskStatus string

const (
	TaskQueued    CleanupTaskStatus = "queued"
	TaskRunning   CleanupTaskStatus = "running"
	TaskWaiting   CleanupTaskStatus = "waiting"
	TaskPaused    CleanupTaskStatus = "paused"
	TaskCompleted CleanupTaskStatus = "completed"
	TaskFailed    CleanupTaskStatus = "failed"
)

// A single persisted task is shared by automatic and manual callers. Checkpoints
// are committed in the same transaction as their database batch.
type CleanupTask struct {
	ID                  string                    `json:"id"`
	Status              CleanupTaskStatus         `json:"status"`
	Automatic           bool                      `json:"automatic"`
	CreatedAt           time.Time                 `json:"created_at"`
	UpdatedAt           time.Time                 `json:"updated_at"`
	FinishedAt          *time.Time                `json:"finished_at,omitempty"`
	PauseRequested      bool                      `json:"pause_requested"`
	CurrentStage        int                       `json:"current_stage"`
	Stages              []*CleanupStage           `json:"stages"`
	Error               string                    `json:"error"`
	WaitReason          string                    `json:"wait_reason"`
	Owner               string                    `json:"owner,omitempty"`
	LeaseUntil          time.Time                 `json:"lease_until"`
	NextRunAt           time.Time                 `json:"next_run_at"`
	Settings            *biz.MaintenanceSettings  `json:"settings"`
	SubmissionKey       string                    `json:"submission_key,omitempty"`
	History             map[string]CleanupHistory `json:"history,omitempty"`
	LastSuccessAt       *time.Time                `json:"last_success_at,omitempty"`
	ConsecutiveTimeouts int                       `json:"consecutive_timeouts,omitempty"`
	StalledAttempts     int                       `json:"stalled_attempts,omitempty"`
	ReducedBatchSize    int                       `json:"reduced_batch_size,omitempty"`
	RecoveryBatches     int                       `json:"recovery_batches,omitempty"`
}

type CleanupHistory struct {
	Through      time.Time `json:"through"`
	LastFullScan time.Time `json:"last_full_scan"`
}

type CleanupStage struct {
	ResourceType   string     `json:"resource_type"`
	RetentionDays  int        `json:"retention_days"`
	CutoffTime     time.Time  `json:"cutoff_time"`
	EstimatedCount *int       `json:"estimated_count,omitempty"`
	ScannedCount   int        `json:"scanned_count"`
	ProcessedCount int        `json:"processed_count"`
	Completed      bool       `json:"completed"`
	Table          string     `json:"table"`
	CursorID       int        `json:"cursor_id"`
	CursorTime     time.Time  `json:"cursor_time"`
	FromTime       *time.Time `json:"from_time,omitempty"`
	Recheck        bool       `json:"recheck,omitempty"`
	ReadSize       int        `json:"read_size,omitempty"`
}

func (s *CleanupStage) DataTime() *time.Time {
	if s.CursorTime.IsZero() {
		return nil
	}
	return &s.CursorTime
}

func (t *CleanupTask) EffectiveBatchSize() int {
	if t.ReducedBatchSize > 0 {
		return min(t.Settings.BatchSize, t.ReducedBatchSize)
	}
	return t.Settings.BatchSize
}

func (t *CleanupTask) active() bool {
	return t.Status == TaskQueued || t.Status == TaskRunning || t.Status == TaskWaiting || t.Status == TaskPaused
}

func (input TriggerGcCleanupInput) days() map[string]int {
	return map[string]int{
		biz.CleanupResourceRequests:       input.RequestsCleanupDays,
		biz.CleanupResourceUsageLogs:      input.UsageLogsCleanupDays,
		biz.CleanupResourceRequestBodies:  input.RequestBodiesCleanupDays,
		biz.CleanupResourceResponseBodies: input.ResponseBodiesCleanupDays,
		biz.CleanupResourceResponseChunks: input.ResponseChunksCleanupDays,
		biz.CleanupResourceCacheWindows:   input.CacheWindowsCleanupDays,
		biz.CleanupResourceUsageArchive:   input.UsageArchiveCleanupDays,
		biz.CleanupResourceChannelProbes:  input.ChannelProbesCleanupDays,
	}
}

func (w *Worker) StartCleanup(ctx context.Context, input TriggerGcCleanupInput, automatic bool) (*CleanupTask, error) {
	days := input.days()
	selected := false
	for _, n := range days {
		if n < 0 || n > 36500 {
			return nil, fmt.Errorf("cleanup retention must be between 1 and 36500 days, or 0 to skip")
		}
		selected = selected || n > 0
	}
	if !selected {
		return nil, fmt.Errorf("select at least one cleanup resource")
	}
	if len(input.SubmissionKey) > 128 {
		return nil, fmt.Errorf("cleanup submission key is too long")
	}
	policy, err := w.SystemService.StoragePolicy(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	task := &CleanupTask{ID: uuid.NewString(), Status: TaskQueued, Automatic: automatic,
		CreatedAt: now, UpdatedAt: now, Settings: policy.Maintenance, SubmissionKey: input.SubmissionKey}
	// CAS and the unique system key serialize simultaneous administrators and
	// scheduled calls across processes, including retries after a lost response.
	for attempt := 0; attempt < 3; attempt++ {
		old, raw, err := w.readTask(ctx, w.Ent)
		if err != nil {
			return nil, err
		}
		if old != nil && (old.active() || (automatic && old.Status == TaskFailed) || (input.SubmissionKey != "" && old.SubmissionKey == input.SubmissionKey)) {
			return old, nil
		}
		if old != nil {
			task.History = old.History
		}
		task.planStages(days)
		ok, err := w.writeTask(ctx, w.Ent, raw, task)
		if err != nil {
			return nil, err
		}
		if ok {
			w.wakeCleanup()
			return task, nil
		}
	}
	return w.CleanupStatus(ctx)
}

// 先查新到期的区间。每轮最多补查一类最久未复查的历史，避免大表同时从头扫描。
func (t *CleanupTask) planStages(days map[string]int) {
	t.Stages = nil
	var review *CleanupStage
	due := t.CreatedAt.AddDate(0, 0, -7)
	// 先清正文、归档用量，再删除请求和执行记录。
	for _, resource := range []string{biz.CleanupResourceRequestBodies, biz.CleanupResourceResponseBodies,
		biz.CleanupResourceResponseChunks, biz.CleanupResourceUsageLogs, biz.CleanupResourceRequests,
		biz.CleanupResourceCacheWindows, biz.CleanupResourceUsageArchive, biz.CleanupResourceChannelProbes} {
		if days[resource] == 0 {
			continue
		}
		stage := &CleanupStage{ResourceType: resource, RetentionDays: days[resource], CutoffTime: t.CreatedAt.AddDate(0, 0, -days[resource])}
		t.Stages = append(t.Stages, stage)
		history := t.History[resource]
		// 这两类记录没有保留条件，完成时已物理删除。过期范围内只剩新到期或迟到的数据。
		if !t.Automatic || history.Through.IsZero() || resource == biz.CleanupResourceCacheWindows || resource == biz.CleanupResourceChannelProbes {
			continue
		}
		// 延长保留期时，补查也不能超过本次截止时间。
		from := history.Through
		if from.After(stage.CutoffTime) {
			from = stage.CutoffTime
		}
		stage.FromTime = &from
		if history.LastFullScan.Before(due) || (review == nil && history.LastFullScan.Equal(due)) {
			review = &CleanupStage{ResourceType: resource, RetentionDays: days[resource], CutoffTime: from, Recheck: true}
			due = history.LastFullScan
		}
	}
	if review != nil {
		t.Stages = append(t.Stages, review)
	}
}

func (t *CleanupTask) completeStage(s *CleanupStage) {
	s.Completed = true
	total := s.ScannedCount
	s.EstimatedCount = &total
	t.CurrentStage++
	if t.History == nil {
		t.History = make(map[string]CleanupHistory)
	}
	h := t.History[s.ResourceType]
	if !s.Recheck {
		h.Through = s.CutoffTime
	}
	if s.FromTime == nil {
		h.LastFullScan = t.CreatedAt
	}
	t.History[s.ResourceType] = h
}

func (w *Worker) CleanupStatus(ctx context.Context) (*CleanupTask, error) {
	task, _, err := w.readTask(ctx, w.Ent)
	return task, err
}

func (w *Worker) SetCleanupPaused(ctx context.Context, id string, paused bool) (*CleanupTask, error) {
	for attempt := 0; attempt < 3; attempt++ {
		task, raw, err := w.readTask(ctx, w.Ent)
		if err != nil {
			return nil, err
		}
		if task == nil || task.ID != id {
			return nil, fmt.Errorf("cleanup task no longer exists")
		}
		if task.Status == TaskCompleted {
			return task, nil
		}
		if paused {
			task.PauseRequested = true
			if task.Owner == "" || task.LeaseUntil.Before(time.Now()) {
				task.Status = TaskPaused
				task.Owner = ""
				task.WaitReason = ""
			}
		} else {
			if task.Owner != "" && task.LeaseUntil.After(time.Now()) {
				return nil, fmt.Errorf("wait for the current cleanup batch to pause")
			}
			policy, err := w.SystemService.StoragePolicy(ctx)
			if err != nil {
				return nil, err
			}
			task.Settings = policy.Maintenance
			task.Status, task.PauseRequested, task.Error, task.Owner = TaskQueued, false, "", ""
			task.WaitReason, task.ConsecutiveTimeouts, task.StalledAttempts = "", 0, 0
			task.NextRunAt = time.Time{}
		}
		task.UpdatedAt = time.Now().UTC()
		ok, err := w.writeTask(ctx, w.Ent, raw, task)
		if err != nil {
			return nil, err
		}
		if ok {
			if !paused {
				w.wakeCleanup()
			}
			return task, nil
		}
	}
	return nil, fmt.Errorf("cleanup task changed; refresh its status")
}

// Keep state reads on the primary when read replicas are configured. A replica
// may be behind the last committed checkpoint and must never grant ownership.
func (w *Worker) readTask(ctx context.Context, client *ent.Client) (*CleanupTask, string, error) {
	if client == w.Ent {
		tx, err := client.Tx(ctx)
		if err != nil {
			return nil, "", err
		}
		defer tx.Rollback()
		return readCleanupTask(ctx, tx.Client(), false)
	}
	return readCleanupTask(ctx, client, false)
}
