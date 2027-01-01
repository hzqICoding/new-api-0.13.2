package model

import (
	"errors"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const (
	seatTransferPrepared  = "prepared"
	seatTransferCommitted = "committed"
	seatTransferAborted   = "aborted"
	maxSeatTransferTokens = 1000
)

type SeatTransferOperation struct {
	ID          string `gorm:"size:32;primaryKey"`
	ActorID     int
	UserID      int    `gorm:"index:idx_seat_transfer_user_state"`
	State       string `gorm:"size:16;index:idx_seat_transfer_user_state"`
	SourceGroup string `gorm:"size:64"`
	TargetGroup string `gorm:"size:64"`
	TokensJSON  string `gorm:"type:text"`
}

type SeatTransferInput struct {
	OperationID  string `json:"operation_id"`
	Action       string `json:"action"`
	SourceGroup  string `json:"source_group"`
	TargetGroup  string `json:"target_group"`
	TokenIDs     []int  `json:"token_ids"`
	CeilingQuota *int   `json:"ceiling_quota"`
}

type seatTransferToken struct {
	OldID  int `json:"old_id"`
	NewID  int `json:"new_id"`
	Status int `json:"status"`
}

type SeatTransferTokenPair struct {
	OldID int `json:"old_id"`
	NewID int `json:"new_id"`
}

type SeatTransferResult struct {
	State  string                  `json:"state"`
	Tokens []SeatTransferTokenPair `json:"tokens"`
}

func (in SeatTransferInput) Valid() bool {
	if in.CeilingQuota != nil && *in.CeilingQuota < 0 {
		return false
	}
	switch in.Action {
	case "prepare":
		if in.SourceGroup == in.TargetGroup || len(in.SourceGroup) > 64 || len(in.TargetGroup) > 64 ||
			!IsCarpoolSeatGroup(in.SourceGroup) || !IsCarpoolSeatGroup(in.TargetGroup) || in.TokenIDs == nil || len(in.TokenIDs) > maxSeatTransferTokens {
			return false
		}
		ids := slices.Clone(in.TokenIDs)
		slices.Sort(ids)
		return len(ids) == 0 || (ids[0] > 0 && len(slices.Compact(ids)) == len(ids))
	case "commit", "abort":
		return in.CeilingQuota != nil && in.SourceGroup == "" && in.TargetGroup == "" && in.TokenIDs == nil
	default:
		return false
	}
}

func SeatTransferPending(userID int) (bool, error) {
	return seatTransferPending(DB, userID)
}

func seatTransferPending(db *gorm.DB, userID int) (bool, error) {
	var pending SeatTransferOperation
	err := db.Select("id").Where("user_id = ? AND state = ?", userID, seatTransferPrepared).Take(&pending).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return err == nil, err
}

func checkSeatTokenMutation(tx *gorm.DB, user *User) error {
	if !IsCarpoolSeatGroup(user.Group) {
		return nil
	}
	pending, err := seatTransferPending(tx, user.Id)
	if err != nil {
		return err
	}
	if pending {
		return ErrAdminResourceConflict
	}
	return nil
}

// AdminSeatTransfer serializes routing changes per user and persists the
// operation before returning the token IDs used by CP's accounting boundary.
func AdminSeatTransfer(userID, actorID, actorRole int, in SeatTransferInput) (SeatTransferResult, error) {
	if userID <= 0 || actorID <= 0 || actorRole < common.RoleAdminUser || len(in.OperationID) != 32 || !in.Valid() {
		return SeatTransferResult{}, ErrAdminResourceConflict
	}
	release, err := beginSeatTransfer(userID)
	if err != nil {
		// A retry after a lost commit response may arrive after requests have
		// resumed. A completed receipt is immutable and needs no relay lock.
		if in.Action == "commit" || in.Action == "abort" {
			return finalizedSeatTransfer(userID, actorID, actorRole, in)
		}
		return SeatTransferResult{}, err
	}
	defer release()
	batchQuotaFlushMu.Lock()
	defer batchQuotaFlushMu.Unlock()

	pairs := []seatTransferToken{}
	var quotaChanges seatTransferQuotaChanges
	result := SeatTransferResult{Tokens: []SeatTransferTokenPair{}}
	// The SQL statements include token keys. Suppress SQL text on errors.
	err = DB.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Transaction(func(tx *gorm.DB) error {
		if err := AssertWriterLease(tx); err != nil {
			return err
		}
		var user User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, userID).Error; err != nil {
			return err
		}
		if user.Role >= actorRole || user.Role != common.RoleCommonUser || (user.Status != common.UserStatusEnabled && in.Action != "abort") {
			return ErrAdminResourceConflict
		}
		op := SeatTransferOperation{ID: in.OperationID, ActorID: actorID, UserID: userID}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&op).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&op, "id = ?", in.OperationID).Error; err != nil {
			return err
		}
		if op.ActorID != actorID || op.UserID != userID {
			return ErrAdminResourceConflict
		}
		if op.TokensJSON != "" {
			if err := common.UnmarshalJsonStr(op.TokensJSON, &pairs); err != nil {
				return err
			}
		}
		switch in.Action {
		case "prepare":
			if op.State != "" {
				ids := slices.Clone(in.TokenIDs)
				slices.Sort(ids)
				if op.State == seatTransferAborted || op.SourceGroup != in.SourceGroup || op.TargetGroup != in.TargetGroup || len(ids) != len(pairs) {
					return ErrAdminResourceConflict
				}
				for i, id := range ids {
					if pairs[i].OldID != id {
						return ErrAdminResourceConflict
					}
				}
				break
			}
			var prepErr error
			pairs, prepErr = prepareSeatTransfer(tx, &user, in, &quotaChanges)
			if prepErr != nil {
				return prepErr
			}
			encoded, err := common.Marshal(pairs)
			if err != nil {
				return err
			}
			op.TokensJSON = string(encoded)
			op.SourceGroup, op.TargetGroup, op.State = in.SourceGroup, in.TargetGroup, seatTransferPrepared
		case "commit", "abort":
			next := seatTransferCommitted
			if in.Action == "abort" {
				next = seatTransferAborted
			}
			if op.State == next {
				break
			}
			if op.State == seatTransferPrepared {
				if err := completeSeatTransfer(tx, &user, op, pairs, next == seatTransferCommitted, *in.CeilingQuota, &quotaChanges); err != nil {
					return err
				}
			} else if op.State != "" || next != seatTransferAborted {
				return ErrAdminResourceConflict
			}
			op.State = next
		}
		result.State = op.State
		return tx.Save(&op).Error
	})
	if err == nil {
		quotaChanges.acknowledge()
	}
	if err != nil {
		return SeatTransferResult{}, err
	}
	if err := InvalidateUserCache(userID); err != nil {
		return SeatTransferResult{}, adminCacheResult(err)
	}
	for _, token := range pairs {
		result.Tokens = append(result.Tokens, SeatTransferTokenPair{token.OldID, token.NewID})
	}
	return result, nil
}

func finalizedSeatTransfer(userID, actorID, actorRole int, in SeatTransferInput) (SeatTransferResult, error) {
	var user User
	if err := DB.Select("id", "role").Take(&user, userID).Error; err != nil {
		return SeatTransferResult{}, err
	}
	if user.Role >= actorRole || user.Role != common.RoleCommonUser {
		return SeatTransferResult{}, ErrAdminResourceConflict
	}
	state := seatTransferCommitted
	if in.Action == "abort" {
		state = seatTransferAborted
	}
	var op SeatTransferOperation
	err := DB.Where("id = ? AND user_id = ? AND actor_id = ? AND state = ?", in.OperationID, userID, actorID, state).Take(&op).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return SeatTransferResult{}, ErrAdminResourceConflict
	}
	if err != nil {
		return SeatTransferResult{}, err
	}
	result := SeatTransferResult{State: state, Tokens: []SeatTransferTokenPair{}}
	if op.TokensJSON != "" {
		// The persisted token receipt also contains the prior status. Decode
		// just the ID pair fields for this read-only response.
		if err := common.UnmarshalJsonStr(op.TokensJSON, &result.Tokens); err != nil {
			return SeatTransferResult{}, err
		}
	}
	if err := InvalidateUserCache(userID); err != nil {
		return SeatTransferResult{}, adminCacheResult(err)
	}
	return result, nil
}

func prepareSeatTransfer(tx *gorm.DB, user *User, in SeatTransferInput, pending *seatTransferQuotaChanges) ([]seatTransferToken, error) {
	if user.Group != in.SourceGroup || !common.IsMasterNode {
		return nil, ErrAdminResourceConflict
	}
	if err := guardWalletMutation(tx, user); err != nil {
		return nil, err
	}
	var current SeatTransferOperation
	err := tx.Where("user_id = ? AND state = ?", user.Id, seatTransferPrepared).Take(&current).Error
	if err == nil {
		return nil, ErrAdminResourceConflict
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	var pendingTasks int64
	if err := tx.Model(&Task{}).Where("user_id = ? AND status NOT IN ?", user.Id, []TaskStatus{TaskStatusSuccess, TaskStatusFailure}).Count(&pendingTasks).Error; err != nil {
		return nil, err
	}
	if pendingTasks != 0 {
		return nil, ErrAdminResourceConflict
	}
	if err := tx.Model(&Midjourney{}).Where("user_id = ? AND progress <> ?", user.Id, "100%").Count(&pendingTasks).Error; err != nil {
		return nil, err
	}
	if pendingTasks != 0 {
		return nil, ErrAdminResourceConflict
	}
	var oldTokens []Token
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ?", user.Id).Order("id ASC").Find(&oldTokens).Error; err != nil {
		return nil, err
	}
	ids := slices.Clone(in.TokenIDs)
	slices.Sort(ids)
	if len(ids) != len(oldTokens) {
		return nil, ErrAdminResourceConflict
	}
	if err := pending.applyUser(tx, user); err != nil {
		return nil, err
	}
	pairs := make([]seatTransferToken, 0, len(ids))
	for i, old := range oldTokens {
		if old.Id != ids[i] || old.Group != user.Group || old.Key == "" || !old.UnlimitedQuota || old.CrossGroupRetry || old.Status == TokenStatusSeatTransfer {
			return nil, ErrAdminResourceConflict
		}
		if err := pending.applyToken(tx, &old); err != nil {
			return nil, err
		}
		// Tombstone the cache key before mutating the DB. Stale async writers
		// cannot republish the old ID. The existing credential falls back to DB.
		if common.RedisEnabled {
			if err := revokeTokenCache(old.Key); err != nil {
				return nil, adminCacheResult(err)
			}
		}
		placeholderKey, err := common.GenerateKey()
		if err != nil {
			return nil, err
		}
		reserved := Token{UserId: user.Id, Group: in.TargetGroup, Key: placeholderKey, Status: common.TokenStatusDisabled,
			DeletedAt: gorm.DeletedAt{Time: time.Now().UTC(), Valid: true}}
		if err := tx.Create(&reserved).Error; err != nil {
			return nil, err
		}
		previousStatus := old.Status
		if err := tx.Model(&old).Update("status", TokenStatusSeatTransfer).Error; err != nil {
			return nil, err
		}
		pairs = append(pairs, seatTransferToken{OldID: old.Id, NewID: reserved.Id, Status: previousStatus})
	}
	return pairs, nil
}

func completeSeatTransfer(tx *gorm.DB, user *User, op SeatTransferOperation, pairs []seatTransferToken, commit bool, ceiling int, pending *seatTransferQuotaChanges) error {
	if user.Group != op.SourceGroup {
		return ErrAdminResourceConflict
	}
	if commit {
		var count int64
		if err := tx.Model(&Token{}).Where("user_id = ?", user.Id).Count(&count).Error; err != nil {
			return err
		}
		if count != int64(len(pairs)) {
			return ErrAdminResourceConflict
		}
	}
	if err := pending.applyUser(tx, user); err != nil {
		return err
	}
	for _, pair := range pairs {
		if err := completeSeatTransferToken(tx, user.Id, op.SourceGroup, op.TargetGroup, pair, commit, pending); err != nil {
			return err
		}
	}
	if !commit {
		return nil
	}
	if ceiling == 0 {
		if err := isolateOpen(tx, user); err != nil {
			return err
		}
	}
	if err := clampCycleWindows(tx, user, ceiling, pairs); err != nil {
		return err
	}
	if err := advanceCreditGeneration(tx, user.Id); err != nil {
		return err
	}
	return tx.Model(user).Updates(map[string]any{"group": op.TargetGroup, "quota": min(user.Quota, ceiling)}).Error
}

func completeSeatTransferToken(tx *gorm.DB, userID int, sourceGroup, targetGroup string, pair seatTransferToken, commit bool, pending *seatTransferQuotaChanges) error {
	reserved := Token{}
	if err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND user_id = ? AND deleted_at IS NOT NULL", pair.NewID, userID).Take(&reserved).Error; err != nil {
		return err
	}
	if err := tx.Unscoped().Delete(&reserved).Error; err != nil {
		return err
	}
	old := Token{}
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND user_id = ?", pair.OldID, userID).Take(&old).Error
	if !commit && errors.Is(err, gorm.ErrRecordNotFound) {
		// Never recreate an explicitly revoked Key during compensation.
		return nil
	}
	if err != nil {
		return err
	}
	if old.Status != TokenStatusSeatTransfer {
		return ErrAdminResourceConflict
	}
	if err := pending.applyToken(tx, &old); err != nil {
		return err
	}
	if !commit {
		return tx.Model(&old).Update("status", pair.Status).Error
	}
	if old.Group != sourceGroup {
		return ErrAdminResourceConflict
	}
	replacement := old
	replacement.Id, replacement.Group, replacement.Status = pair.NewID, targetGroup, pair.Status
	// Keep the historical token row and its ID, but free the unique credential
	// for the replacement. The placeholder is never returned as a credential.
	if err := tx.Model(&old).Updates(map[string]any{"key": reserved.Key, "status": pair.Status}).Error; err != nil {
		return err
	}
	if err := tx.Delete(&old).Error; err != nil {
		return err
	}
	return tx.Create(&replacement).Error
}
