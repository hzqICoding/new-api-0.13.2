package model

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"sync/atomic"
)

const (
	SeatPacingKey = "CarpoolSeatPacing"
	rateGroupsKey = "ModelRequestRateLimitGroup"
	rpmKey        = "CarpoolPersonalRPM"
	guardKey      = "CarpoolCancelGuard"
)

type PersonalRPM struct {
	Enabled *bool            `json:"enabled"`
	Default int              `json:"default_rpm"`
	Groups  map[string][]int `json:"group_rpms"`
	Users   map[int]int      `json:"user_rpms,omitempty"`
}

func (p PersonalRPM) Valid() bool {
	if p.Enabled == nil || p.Default < 1 || p.Default > 300 {
		return false
	}
	for k, v := range p.Groups {
		if !IsCarpoolSeatGroup(k) || len(v) != 2 || v[0] < 1 || v[1] < 1 || v[0] > 300 || v[1] > 300 {
			return false
		}
	}
	for id, v := range p.Users {
		if id <= 0 || v < 1 || v > 300 {
			return false
		}
	}
	return true
}
func ApplyTraffic(ctx context.Context, p *PersonalRPM, b *CancelBudget, pacing []byte) error {
	if p == nil && b == nil && pacing == nil {
		return nil
	}
	sensitiveOptionMu.Lock()
	defer sensitiveOptionMu.Unlock()
	values := map[string]string{}
	if pacing != nil {
		values[SeatPacingKey] = string(pacing)
	}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if p != nil {
			if !p.Valid() {
				return errors.New("invalid RPM")
			}
			var row Option
			res := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(&Option{Key: rateGroupsKey}).Limit(1).Find(&row)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				common.OptionMapRWMutex.RLock()
				row.Value = common.OptionMap[rateGroupsKey]
				common.OptionMapRWMutex.RUnlock()
				if row.Value == "" {
					row.Value = setting.ModelRequestRateLimitGroup2JSONString()
				}
			}
			var groups map[string]json.RawMessage
			if common.UnmarshalJsonStr(row.Value, &groups) != nil || groups == nil {
				return errors.New("invalid existing rate limits")
			}
			for k := range groups {
				if IsCarpoolSeatGroup(k) {
					delete(groups, k)
				}
			}
			if *p.Enabled {
				for k, v := range p.Groups {
					groups[k], _ = common.Marshal(v)
				}
			}
			raw, err := common.Marshal(groups)
			if err != nil {
				return err
			}
			var check map[string][2]int
			if err = common.Unmarshal(raw, &check); err != nil {
				return err
			}
			values[rateGroupsKey] = string(raw)
			raw, err = common.Marshal(p)
			if err != nil {
				return err
			}
			values[rpmKey] = string(raw)
		}
		if b != nil {
			if !b.Valid() {
				return errors.New("invalid guard")
			}
			raw, err := common.Marshal(b)
			if err != nil {
				return err
			}
			values[guardKey] = string(raw)
		}
		for key, value := range values {
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&Option{Key: key, Value: value}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	common.OptionMapRWMutex.Lock()
	defer common.OptionMapRWMutex.Unlock()
	if common.OptionMap == nil {
		common.OptionMap = map[string]string{}
	}
	for k, v := range values {
		common.OptionMap[k] = v
	}
	if p != nil {
		publishRPM(values[rpmKey])
		return setting.UpdateModelRequestRateLimitGroupByJSONString(values[rateGroupsKey])
	}
	return nil
}
func CurrentCancelBudget(base CancelBudget) CancelBudget {
	common.OptionMapRWMutex.RLock()
	raw := common.OptionMap[guardKey]
	common.OptionMapRWMutex.RUnlock()
	var b CancelBudget
	if base.Enabled && common.UnmarshalJsonStr(raw, &b) == nil && b.Valid() {
		return b
	}
	return base
}

var personalLimits atomic.Pointer[PersonalRPM]

func publishRPM(raw string) {
	var p PersonalRPM
	if common.UnmarshalJsonStr(raw, &p) == nil && p.Valid() {
		personalLimits.Store(&p)
	}
}
func ManagedRPM(group string, user int) (int, int, bool) {
	if !IsCarpoolSeatGroup(group) {
		return 0, 0, false
	}
	p := personalLimits.Load()
	if p == nil {
		return 0, 0, false
	}
	if !*p.Enabled {
		return 0, 0, true
	}
	if n := p.Users[user]; n > 0 {
		return n, n, true
	}
	if v := p.Groups[group]; len(v) == 2 {
		return v[0], v[1], true
	}
	return p.Default, p.Default, true
}
