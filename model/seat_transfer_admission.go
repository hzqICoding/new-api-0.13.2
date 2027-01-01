package model

import (
	"strings"
	"sync"
	"sync/atomic"
)

const TokenStatusSeatTransfer = 5

func IsCarpoolSeatGroup(group string) bool {
	return strings.HasPrefix(group, "cptm-") || strings.HasPrefix(group, "carpool-")
}

type seatRelayState struct {
	active     int
	changing   bool
	lowBalance bool
}

var seatRelayAdmissions = struct {
	sync.Mutex
	users map[int]*seatRelayState
}{users: make(map[int]*seatRelayState)}

// A lookup that overlaps a transfer must re-read the token after admission.
// Steady-state requests, including on previously moved seats, need one lookup.
var seatRouteRevision atomic.Uint64

func SeatRouteRevision() uint64 { return seatRouteRevision.Load() }

// BeginSeatRelay keeps a same-process transfer from crossing request settlement.
func BeginSeatRelay(userID int) func() {
	release, _ := BeginSeatRelayWithStatus(userID)
	return release
}

// BeginSeatRelayWithStatus distinguishes a low-wallet retry from a transfer.
func BeginSeatRelayWithStatus(userID int) (release func(), lowBalanceBusy bool) {
	release, lowBalanceBusy, _ = BeginSeatRelayChecked(userID)
	return
}
func beginSeatRelayLocked(userID int) (func(), bool) {
	state := seatRelayAdmissions.users[userID]
	if state == nil {
		state = &seatRelayState{}
		seatRelayAdmissions.users[userID] = state
	}
	if state.changing || state.lowBalance {
		return nil, state.lowBalance
	}
	state.active++
	return func() {
		seatRelayAdmissions.Lock()
		defer seatRelayAdmissions.Unlock()
		state.active--
		if state.active == 0 {
			state.lowBalance = false
		}
		if state.active == 0 && !state.changing {
			if g := resetGates[userID]; g != nil {
				close(g.drained)
			}
			delete(seatRelayAdmissions.users, userID)
		}
	}, false
}

// TryExclusiveSeatRelay upgrades the current admitted request in place. The
// middleware's deferred release covers retries, settlement and error returns.
func TryExclusiveSeatRelay(userID int) bool {
	seatRelayAdmissions.Lock()
	defer seatRelayAdmissions.Unlock()
	state := seatRelayAdmissions.users[userID]
	if state == nil || state.active != 1 || state.changing || state.lowBalance {
		return false
	}
	state.lowBalance = true
	return true
}

func beginSeatTransfer(userID int) (func(), error) {
	seatRelayAdmissions.Lock()
	defer seatRelayAdmissions.Unlock()
	if resetGates[userID] != nil {
		return nil, ErrAdminResourceConflict
	}
	state := seatRelayAdmissions.users[userID]
	if state == nil {
		state = &seatRelayState{}
		seatRelayAdmissions.users[userID] = state
	}
	if state.active != 0 && !DurableSeatWalletEnabled() || state.changing {
		return nil, ErrAdminResourceConflict
	}
	state.changing = true
	return func() {
		seatRelayAdmissions.Lock()
		defer seatRelayAdmissions.Unlock()
		seatRouteRevision.Add(1)
		state.changing = false
		if state.active == 0 {
			delete(seatRelayAdmissions.users, userID)
		}
	}, nil
}
