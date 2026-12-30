package model

import (
	"context"
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// All fields except immutable ids and deadlines share the lock used by
// BeginSeatRelayWithStatus. Waiting never owns that lock or a billing ticket.
type resetBarrier struct {
	operation, lease string
	until            time.Time
	drained          chan struct{}
	done             chan struct{}
	timer            *time.Timer
	preparing        bool
}

type resetWaiter struct{ ready chan struct{} }

var resetGates = map[int]*resetBarrier{}
var resetQueues = map[int][]*resetWaiter{}
var resetWaiting int
var ErrSeatResetBusy = errors.New("seat temporarily unavailable")

func endBarrierLocked(id int, g *resetBarrier) {
	if g == nil || resetGates[id] != g {
		return
	}
	delete(resetGates, id)
	if g.timer != nil {
		g.timer.Stop()
	}
	close(g.done)
	seatRouteRevision.Add(1)
	wakeResetLocked(id)
}

func wakeResetLocked(id int) {
	if queue := resetQueues[id]; len(queue) > 0 && resetGates[id] == nil {
		select {
		case queue[0].ready <- struct{}{}:
		default:
		}
	}
}

func releaseBarrier(id int, op, lease string) {
	seatRelayAdmissions.Lock()
	defer seatRelayAdmissions.Unlock()
	if g := resetGates[id]; g != nil && g.operation == op && (lease == "" || lease == g.lease) {
		endBarrierLocked(id, g)
	}
}

func currentBarrier(id int, lease string) bool {
	seatRelayAdmissions.Lock()
	defer seatRelayAdmissions.Unlock()
	g := resetGates[id]
	return g != nil && g.lease == lease && time.Now().Before(g.until)
}

func beginBarrier(ctx context.Context, id int, op string, expiry int64, drain time.Duration) (*resetBarrier, error) {
	g := &resetBarrier{operation: op, lease: common.GetUUID(), until: minTime(time.Now().Add(30*time.Second), time.Unix(expiry, 0)), drained: make(chan struct{}), done: make(chan struct{}), preparing: true}
	seatRelayAdmissions.Lock()
	s := seatRelayAdmissions.users[id]
	prior := resetGates[id]
	if s != nil && s.changing || len(resetQueues[id]) > 0 || prior != nil && (prior.operation != op || prior.preparing) || time.Until(g.until) <= 0 {
		seatRelayAdmissions.Unlock()
		return nil, ErrSeatResetBusy
	}
	endBarrierLocked(id, prior)
	resetGates[id] = g
	g.timer = time.AfterFunc(time.Until(g.until), func() { releaseBarrier(id, op, g.lease) })
	if s == nil || s.active == 0 {
		close(g.drained)
	}
	seatRelayAdmissions.Unlock()
	timer := time.NewTimer(min(drain, 18*time.Second))
	defer timer.Stop()
	select {
	case <-g.drained:
		if ctx.Err() == nil && currentBarrier(id, g.lease) {
			return g, nil
		}
	case <-ctx.Done():
	case <-g.done:
	case <-timer.C:
	}
	releaseBarrier(id, op, g.lease)
	return nil, ErrSeatResetBusy
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// The head alone is woken, and hands the queue on before it tries admission.
// The second check at actual seat registration handles a newly closed gate.
func WaitSeatReset(ctx context.Context, id int, deadline time.Time) error {
	seatRelayAdmissions.Lock()
	if resetGates[id] == nil && len(resetQueues[id]) == 0 {
		seatRelayAdmissions.Unlock()
		return ctx.Err()
	}
	if resetWaiting >= 64 || len(resetQueues[id]) >= 8 {
		seatRelayAdmissions.Unlock()
		return ErrSeatResetBusy
	}
	if deadline.IsZero() {
		deadline = time.Now().Add(20 * time.Second)
	}
	if end, ok := ctx.Deadline(); ok {
		deadline = minTime(end, deadline)
	}
	gate := resetGates[id]
	w := &resetWaiter{ready: make(chan struct{}, 1)}
	resetQueues[id] = append(resetQueues[id], w)
	resetWaiting++
	wakeResetLocked(id)
	seatRelayAdmissions.Unlock()
	defer func() {
		seatRelayAdmissions.Lock()
		defer seatRelayAdmissions.Unlock()
		queue := resetQueues[id]
		for i, other := range queue {
			if w == other {
				resetQueues[id] = append(queue[:i], queue[i+1:]...)
				resetWaiting--
				break
			}
		}
		if len(resetQueues[id]) == 0 {
			delete(resetQueues, id)
		}
		wakeResetLocked(id)
	}()
	// A legitimate waiter with less headroom preempts this temporary
	// barrier. A concurrent apply must still hold the capability at commit.
	if gate != nil {
		preempt := time.AfterFunc(max(0, time.Until(deadline)-min(time.Second, time.Until(deadline)/4)), func() {
			if ctx.Err() == nil {
				releaseBarrier(id, gate.operation, gate.lease)
			}
		})
		defer preempt.Stop()
	}
	timer := time.NewTimer(max(0, time.Until(deadline)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ErrSeatResetBusy
	case <-w.ready:
		if !time.Now().Before(deadline) {
			return ErrSeatResetBusy
		}
		return ctx.Err()
	}
}

func BeginSeatRelayChecked(userID int) (func(), bool, bool) {
	seatRelayAdmissions.Lock()
	defer seatRelayAdmissions.Unlock()
	if resetGates[userID] != nil {
		return nil, false, true
	}
	release, busy := beginSeatRelayLocked(userID)
	return release, busy, false
}

// Already-admitted requests may still reserve their wallet while draining.
// Once the active count reaches zero every new debit must pass admission again.
func resetBlocksMutation(id int, allowDraining bool) bool {
	seatRelayAdmissions.Lock()
	defer seatRelayAdmissions.Unlock()
	g := resetGates[id]
	state := seatRelayAdmissions.users[id]
	return g != nil && !(allowDraining && g.preparing && state != nil && state.active > 0)
}

func seatActive(id int) bool {
	seatRelayAdmissions.Lock()
	defer seatRelayAdmissions.Unlock()
	s := seatRelayAdmissions.users[id]
	return s != nil && s.active != 0
}

// Realtime sessions are accounted as one open wallet until the last frame.
// Waiting on the drain inside that same session would deadlock. Yield an
// uncommitted drain to a new round; never interrupt the admitted stream.
func CheckSeatRealtimeRound(ctx context.Context, userID, tokenID int, key, group string) error {
	if !ResetV2Selected(userID) {
		return nil
	}
	seatRelayAdmissions.Lock()
	state := seatRelayAdmissions.users[userID]
	if state == nil || state.active == 0 || state.changing {
		seatRelayAdmissions.Unlock()
		return ErrSeatResetBusy
	}
	if g := resetGates[userID]; g != nil {
		if !g.preparing {
			seatRelayAdmissions.Unlock()
			return ErrSeatResetBusy
		}
		endBarrierLocked(userID, g)
	}
	seatRelayAdmissions.Unlock()
	token, err := ReadRelayToken(ctx, key)
	if err != nil || token == nil || token.UserId != userID || token.Id != tokenID || token.Group != group || token.Status != common.TokenStatusEnabled {
		return ErrSeatResetBusy
	}
	user, err := ReadRelayUser(ctx, userID)
	if err != nil || user == nil || user.Status != common.UserStatusEnabled || user.Group != group {
		return ErrSeatResetBusy
	}
	return nil
}
