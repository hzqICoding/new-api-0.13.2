package model

import (
	"math"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

type seatTransferQuotaChange struct {
	kind  int
	id    int
	delta int
}

type seatTransferQuotaChanges []seatTransferQuotaChange

// The flush lock stops the worker moving pending deltas into a detached
// batch. Keeping the entries queued until commit makes a rolled back SQL
// transaction leave exactly the original debits/refunds for the worker.
func (entries *seatTransferQuotaChanges) read(kind, id int) int64 {
	batchUpdateLocks[kind].Lock()
	delta := batchUpdateStores[kind][id]
	batchUpdateLocks[kind].Unlock()
	if delta != 0 {
		*entries = append(*entries, seatTransferQuotaChange{kind, id, delta})
	}
	return int64(delta)
}

func (entries seatTransferQuotaChanges) acknowledge() {
	for _, entry := range entries {
		batchUpdateLocks[entry.kind].Lock()
		queue := batchUpdateStores[entry.kind]
		remaining := queue[entry.id] - entry.delta
		if remaining == 0 {
			delete(queue, entry.id)
		} else {
			queue[entry.id] = remaining
		}
		batchUpdateLocks[entry.kind].Unlock()
	}
}

func (entries *seatTransferQuotaChanges) applyUser(tx *gorm.DB, user *User) error {
	delta := entries.read(BatchUpdateTypeUserQuota, user.Id)
	if delta == 0 {
		return nil
	}
	next, ok := seatTransferQuotaSum(user.Quota, delta)
	if !ok {
		return ErrAdminResourceConflict
	}
	user.Quota = next
	return tx.Model(user).UpdateColumn("quota", next).Error
}

func (entries *seatTransferQuotaChanges) applyToken(tx *gorm.DB, token *Token) error {
	delta := entries.read(BatchUpdateTypeTokenQuota, token.Id)
	if delta == 0 {
		return nil
	}
	if delta == math.MinInt64 {
		return ErrAdminResourceConflict
	}
	remain, remainOK := seatTransferQuotaSum(token.RemainQuota, delta)
	used, usedOK := seatTransferQuotaSum(token.UsedQuota, -delta)
	if !remainOK || !usedOK {
		return ErrAdminResourceConflict
	}
	token.RemainQuota, token.UsedQuota, token.AccessedTime = remain, used, common.GetTimestamp()
	return tx.Model(token).Updates(map[string]any{"remain_quota": remain, "used_quota": used, "accessed_time": token.AccessedTime}).Error
}

func seatTransferQuotaSum(initial int, delta int64) (int, bool) {
	if delta > math.MaxInt32-int64(initial) || delta < math.MinInt32-int64(initial) {
		return 0, false
	}
	return int(int64(initial) + delta), true
}
