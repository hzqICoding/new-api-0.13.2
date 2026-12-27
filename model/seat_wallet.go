package model

import (
	"context"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// GetSeatWalletQuota includes queued deltas exactly once, even during a batch
// flush. Never authorize a paused/zeroed wallet from a pending credit alone.
func GetSeatWalletQuota(userID int) (int, error) {
	return seatWalletQuota(userID, func() (int, error) { return GetUserQuota(userID, true) })
}

// ReadRelaySeatWallet reads the wallet and pending deltas without refreshing
// the Redis quota cache. Billing still authorizes from the actual model price.
func ReadRelaySeatWallet(ctx context.Context, userID int) (int, error) {
	return seatWalletQuota(userID, func() (int, error) {
		var quota int
		err := relayIdentityDB(ctx).Model(&User{}).Where("id = ?", userID).Select("quota").Find(&quota).Error
		return quota, err
	})
}

func seatWalletQuota(userID int, load func() (int, error)) (int, error) {
	if !common.BatchUpdateEnabled {
		return load()
	}
	batchQuotaFlushMu.RLock()
	defer batchQuotaFlushMu.RUnlock()
	quota, err := load()
	if err != nil || quota <= 0 {
		return quota, err
	}
	const kind = BatchUpdateTypeUserQuota
	batchUpdateLocks[kind].Lock()
	delta := batchUpdateStores[kind][userID]
	batchUpdateLocks[kind].Unlock()
	total, ok := seatTransferQuotaSum(quota, int64(delta))
	if !ok {
		return 0, ErrAdminResourceConflict
	}
	return total, nil
}

// RecentSeatCacheHit is only consulted for a high-risk last text request.
// Keep the lookup bounded and avoid reading request or response content.
func RecentSeatCacheHit(ctx context.Context, userID, tokenID int, modelName string, estimatedPrompt, maxRecentCost int) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	now := time.Now().Unix()
	var last Log
	err := LOG_DB.WithContext(ctx).Select("prompt_tokens", "quota", "other").
		Where("user_id = ? AND token_id = ? AND model_name = ? AND type = ?", userID, tokenID, modelName, LogTypeConsume).
		Where("created_at BETWEEN ? AND ?", now-900, now).
		Order("id DESC").Limit(1).Find(&last).Error
	if err != nil || last.Quota <= 0 || last.Quota > maxRecentCost || last.PromptTokens <= 0 || last.PromptTokens > estimatedPrompt*5/4 {
		return false, err
	}
	cached := usageAggregateCachedTokens([]byte(last.Other))
	total := int64(last.PromptTokens)
	return cached <= total && cached*10 >= total*9 && cached*5 >= int64(estimatedPrompt)*4, nil
}
