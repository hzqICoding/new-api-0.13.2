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
	active   int
	changing bool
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
	seatRelayAdmissions.Lock()
	defer seatRelayAdmissions.Unlock()
	state := seatRelayAdmissions.users[userID]
	if state == nil {
		state = &seatRelayState{}
		seatRelayAdmissions.users[userID] = state
	}
	if state.changing {
		return nil
	}
	state.active++
	return func() {
		seatRelayAdmissions.Lock()
		defer seatRelayAdmissions.Unlock()
		state.active--
		if state.active == 0 {
			delete(seatRelayAdmissions.users, userID)
		}
	}
}

func beginSeatTransfer(userID int) (func(), error) {
	seatRelayAdmissions.Lock()
	defer seatRelayAdmissions.Unlock()
	state := seatRelayAdmissions.users[userID]
	if state == nil {
		state = &seatRelayState{}
		seatRelayAdmissions.users[userID] = state
	}
	if state.active != 0 || state.changing {
		return nil, ErrAdminResourceConflict
	}
	state.changing = true
	return func() {
		seatRelayAdmissions.Lock()
		defer seatRelayAdmissions.Unlock()
		seatRouteRevision.Add(1)
		delete(seatRelayAdmissions.users, userID)
	}, nil
}
