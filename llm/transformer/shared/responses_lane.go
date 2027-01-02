package shared

import (
	"sync"
	"time"
)

type ResponsesBudget struct {
	mu     sync.Mutex
	used   int
	limit  int
	adjust func(int) bool
	expire func()
}

func NewResponsesBudget(limit int) *ResponsesBudget { return &ResponsesBudget{limit: limit} }

// NewConnectionBudget shares admission with the instance while preserving the
// per-connection bound. Eviction may release another lane on this same budget.
func NewConnectionBudget(limit int, adjust func(int) bool, expire func()) *ResponsesBudget {
	return &ResponsesBudget{limit: limit, adjust: adjust, expire: expire}
}

func (b *ResponsesBudget) Replace(previous, next int) bool {
	delta := next - previous
	if delta == 0 {
		return true
	}
	b.mu.Lock()
	if delta > b.limit-b.used && delta <= b.limit && b.expire != nil {
		// The expiry timer may not have run yet. Never evict a live sibling
		// to satisfy the connection limit, or hold its budget during expiry.
		b.mu.Unlock()
		b.expire()
		b.mu.Lock()
	}
	if delta > b.limit-b.used {
		b.mu.Unlock()
		return false
	}
	b.used += delta
	b.mu.Unlock()
	if b.adjust != nil && !b.adjust(delta) {
		b.mu.Lock()
		b.used -= delta
		b.mu.Unlock()
		return false
	}
	return true
}

type ResponsesRecord struct {
	ID           string
	Origin       ResponsesOrigin
	Snapshot     *ResponsesSnapshot
	PendingVideo bool

	// Keep the backoff on the delivered parent, never on a channel or a
	// physical upstream socket: recovery replaces that socket.
	RecoveredRefusals uint8
	FullTurnsLeft     uint8
	PeerMessageLimit  int64
}

type ResponsesLane struct {
	id               string
	affinityOnce     sync.Once
	affinitySeed     string
	budget           *ResponsesBudget
	mu               sync.Mutex
	record           ResponsesRecord
	size             int
	retainedAt       time.Time
	reason           string
	lostWarmupID     string
	lostWarmupReason string
	warmupReserved   int
	uploadBytes      int
	uploadMode       string
	cacheDisabled    bool
	closed           bool
	leases           map[ResponsesOrigin]responsesLaneLease
}

func NewResponsesLane(id string, budget *ResponsesBudget) *ResponsesLane {
	return &ResponsesLane{id: id, budget: budget, leases: make(map[ResponsesOrigin]responsesLaneLease)}
}

func (l *ResponsesLane) ID() string               { return l.id }
func (l *ResponsesLane) Budget() *ResponsesBudget { return l.budget }

// A continuation can omit the root's cache key. Even an absent hint must
// stay absent: changing a handshake header would split the pool mid-lane.
func (l *ResponsesLane) BindAffinitySeed(digest string) string {
	l.affinityOnce.Do(func() { l.affinitySeed = digest })
	return l.affinitySeed
}

func (l *ResponsesLane) Record() ResponsesRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.record
}

// BeginUpload is called by the serial dispatcher, before the attempt is visible.
func (l *ResponsesLane) BeginUpload(size int, mode string, cacheEnabled bool) {
	l.mu.Lock()
	l.uploadBytes, l.uploadMode, l.cacheDisabled = size, mode, !cacheEnabled
	l.mu.Unlock()
}

func (l *ResponsesLane) Upload() (int, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.uploadBytes, l.uploadMode
}

func (l *ResponsesLane) CacheEnabled() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.cacheDisabled
}

// SetWarmupReservation lends an already charged warmup to the merged turn.
// RememberReserved consumes it only on commit. A rejected turn can take it
// back without competing for capacity with another stream on the connection.
func (l *ResponsesLane) SetWarmupReservation(size int) {
	l.mu.Lock()
	l.warmupReserved = size
	l.mu.Unlock()
}

func (l *ResponsesLane) WarmupReservation() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.warmupReserved
}

func (l *ResponsesLane) TakeWarmupReservation() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	size := l.warmupReserved
	l.warmupReserved = 0
	return size
}

func (l *ResponsesLane) ForgetWarmup(id, reason string) {
	l.mu.Lock()
	l.lostWarmupID, l.lostWarmupReason = id, reason
	l.mu.Unlock()
}

// Only attribute a miss to the ID actually dropped on this lane.
func (l *ResponsesLane) HistoryReason(id string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if id != "" && id == l.lostWarmupID {
		return l.lostWarmupReason
	}
	if id != l.record.ID {
		return ""
	}
	return l.reason
}

func (l *ResponsesLane) RetainedHistory() (time.Time, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.retainedAt, l.size
}

// RejectParent invalidates only the ID referenced by a failed continuation.
// A different ID (including a later completed turn) remains usable.
func (l *ResponsesLane) RejectParent(id string) {
	l.mu.Lock()
	if l.record.ID != id {
		l.mu.Unlock()
		return
	}
	l.budget.Replace(l.size, 0)
	l.record, l.size = ResponsesRecord{}, 0
	l.retainedAt, l.reason = time.Time{}, ""
	l.mu.Unlock()
	l.RetireLeases()
}

// DropHistory never revokes the upstream socket lease: native continuation
// needs the ID and origin, not the locally replayable copy.
func (l *ResponsesLane) DropHistory(reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.record.Snapshot != nil {
		l.budget.Replace(l.size, 0)
		l.record.Snapshot, l.size = nil, 0
		l.retainedAt, l.reason = time.Time{}, reason
	}
}

func (l *ResponsesLane) Remember(record ResponsesRecord) {
	l.RememberReserved(record, 0, "")
}

// RememberReserved atomically transfers the in-flight input/output reservation
// to the completed snapshot. Other lanes cannot acquire these bytes mid-commit.
func (l *ResponsesLane) RememberReserved(record ResponsesRecord, reserved int, reason string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	reserved += l.warmupReserved
	l.warmupReserved = 0
	if l.closed {
		l.budget.Replace(reserved, 0)
		return ""
	}
	l.retainedAt, l.reason = time.Time{}, ""
	size := record.Snapshot.Size()
	if !l.budget.Replace(l.size+reserved, size) {
		record.Snapshot = nil
		size = 0
		l.budget.Replace(l.size+reserved, 0)
		l.reason = "capacity"
	} else if record.Snapshot != nil {
		l.retainedAt = time.Now()
	} else if l.cacheDisabled {
		l.reason = "disabled"
	} else if reason != "" {
		l.reason = reason
	} else {
		l.reason = "incomplete"
	}
	l.record, l.size = record, size
	if record.Snapshot != nil {
		return "stored"
	}
	return l.reason
}

type responsesLaneLease struct {
	available func(string) bool
	retire    func()
}

// CanContinue checks the original socket without extending its lifetime or dialing.
// Never call transport code while holding the lane lock: eviction takes the reverse path.
func (l *ResponsesLane) CanContinue(record ResponsesRecord) bool {
	l.mu.Lock()
	lease, ok := l.leases[record.Origin]
	valid := !l.closed && l.record.ID == record.ID
	l.mu.Unlock()
	return valid && ok && lease.available(record.ID)
}

func (l *ResponsesLane) RegisterLease(origin ResponsesOrigin, available func(string) bool, retire func()) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.leases[origin] = responsesLaneLease{available: available, retire: retire}
	return true
}

func (l *ResponsesLane) ForgetLease(origin ResponsesOrigin) {
	l.mu.Lock()
	delete(l.leases, origin)
	l.mu.Unlock()
}

func (l *ResponsesLane) RetireLeases() {
	l.mu.Lock()
	leases := l.leases
	l.leases = make(map[ResponsesOrigin]responsesLaneLease)
	l.mu.Unlock()
	for _, lease := range leases {
		lease.retire()
	}
}

func (l *ResponsesLane) Close() {
	l.mu.Lock()
	l.closed = true
	l.budget.Replace(l.size, 0)
	l.size = 0
	l.record = ResponsesRecord{}
	l.mu.Unlock()
	l.RetireLeases()
}
