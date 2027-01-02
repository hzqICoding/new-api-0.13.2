package model

import (
	"context"
	"strings"

	"github.com/QuantumNous/new-api/constant"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	MidjourneySuccess = "SUCCESS"
	MidjourneyFailure = "FAILURE"
	MidjourneyUnknown = "UNKNOWN"
)

// TerminalOutcome applies to stored rows. The old poller wrote local errors as
// failures, even though it did not know the provider's outcome.
func (midjourney *Midjourney) TerminalOutcome() bool {
	return midjourney.Status == MidjourneySuccess || midjourney.Status == MidjourneyFailure &&
		midjourney.FinishTime > 0 && !strings.HasPrefix(midjourney.FailReason, "获取渠道信息失败，请联系管理员，渠道ID：") &&
		midjourney.FailReason != "上游任务超时（超过1小时）"
}

type Midjourney struct {
	Id          int    `json:"id"`
	Code        int    `json:"code"`
	UserId      int    `json:"user_id" gorm:"index"`
	Action      string `json:"action" gorm:"type:varchar(40);index"`
	MjId        string `json:"mj_id" gorm:"index"`
	Prompt      string `json:"prompt"`
	PromptEn    string `json:"prompt_en"`
	Description string `json:"description"`
	State       string `json:"state"`
	SubmitTime  int64  `json:"submit_time" gorm:"index"`
	StartTime   int64  `json:"start_time" gorm:"index"`
	FinishTime  int64  `json:"finish_time" gorm:"index"`
	ImageUrl    string `json:"image_url"`
	VideoUrl    string `json:"video_url"`
	VideoUrls   string `json:"video_urls"`
	Status      string `json:"status" gorm:"type:varchar(20);index"`
	Progress    string `json:"progress" gorm:"type:varchar(30);index"`
	FailReason  string `json:"fail_reason"`
	ChannelId   int    `json:"channel_id"`
	Quota       int    `json:"quota"`
	Buttons     string `json:"buttons"`
	Properties  string `json:"properties"`

	LegacyPaidQuota int `json:"-" gorm:"not null;default:0"`
}

func (midjourney Midjourney) noChargeWithoutTaskID() bool {
	if midjourney.MjId != "" || midjourney.LegacyPaidQuota != 0 {
		return false
	}
	if (midjourney.Status == MidjourneyUnknown && midjourney.Quota == 0) ||
		midjourney.Action == constant.MjActionInPaint || midjourney.Action == constant.MjActionCustomZoom {
		return true
	}
	// These are explicit submission rejections. SwapFace never charged the
	// duplicate and queued responses which other actions could charge.
	switch midjourney.Code {
	case 3, 4, 23, 24:
		return true
	case 21, 22:
		return midjourney.Action == constant.MjActionSwapFace
	}
	return false
}

func MigrateMidjourneyLegacyPayment(db *gorm.DB) error {
	if db == nil {
		return ErrWalletUnavailable
	}
	if db.Migrator().HasTable(&Midjourney{}) && !db.Migrator().HasColumn(&Midjourney{}, "legacy_paid_quota") {
		return db.Migrator().AddColumn(&Midjourney{}, "LegacyPaidQuota")
	}
	return nil
}

func MidjourneyLegacyPaymentReady(db *gorm.DB) bool {
	return db != nil && (!db.Migrator().HasTable(&Midjourney{}) || db.Migrator().HasColumn(&Midjourney{}, "legacy_paid_quota"))
}

// TaskQueryParams 用于包含所有搜索条件的结构体，可以根据需求添加更多字段
type TaskQueryParams struct {
	ChannelID      string
	MjID           string
	StartTimestamp string
	EndTimestamp   string
}

func GetAllUserTask(userId int, startIdx int, num int, queryParams TaskQueryParams) []*Midjourney {
	var tasks []*Midjourney
	var err error

	// 初始化查询构建器
	query := DB.Where("user_id = ?", userId)

	if queryParams.MjID != "" {
		query = query.Where("mj_id = ?", queryParams.MjID)
	}
	if queryParams.StartTimestamp != "" {
		// 假设您已将前端传来的时间戳转换为数据库所需的时间格式，并处理了时间戳的验证和解析
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != "" {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}

	// 获取数据
	err = query.Order("id desc").Limit(num).Offset(startIdx).Find(&tasks).Error
	if err != nil {
		return nil
	}

	return tasks
}

func GetAllTasks(startIdx int, num int, queryParams TaskQueryParams) []*Midjourney {
	var tasks []*Midjourney
	var err error

	// 初始化查询构建器
	query := DB

	// 添加过滤条件
	if queryParams.ChannelID != "" {
		query = query.Where("channel_id = ?", queryParams.ChannelID)
	}
	if queryParams.MjID != "" {
		query = query.Where("mj_id = ?", queryParams.MjID)
	}
	if queryParams.StartTimestamp != "" {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != "" {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}

	// 获取数据
	err = query.Order("id desc").Limit(num).Offset(startIdx).Find(&tasks).Error
	if err != nil {
		return nil
	}

	return tasks
}

func GetAllUnFinishTasks() []*Midjourney {
	tasks, _ := ListMidjourneyTasksToPoll(context.Background())
	return tasks
}

func ListMidjourneyTasksToPoll(ctx context.Context) ([]*Midjourney, error) {
	var tasks []*Midjourney
	err := DB.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Where("COALESCE(status, '') NOT IN ?", []string{MidjourneySuccess, MidjourneyFailure}).
		Where("COALESCE(status, '') <> ? OR COALESCE(mj_id, '') <> ''", MidjourneyUnknown).
		Find(&tasks).Error
	return tasks, err
}

func GetByOnlyMJId(mjId string) *Midjourney {
	var mj *Midjourney
	var err error
	err = DB.Where("mj_id = ?", mjId).First(&mj).Error
	if err != nil {
		return nil
	}
	return mj
}

func GetByMJId(userId int, mjId string) *Midjourney {
	var mj *Midjourney
	var err error
	err = DB.Where("user_id = ? and mj_id = ?", userId, mjId).First(&mj).Error
	if err != nil {
		return nil
	}
	return mj
}

func GetByMJIds(userId int, mjIds []string) []*Midjourney {
	var mj []*Midjourney
	var err error
	err = DB.Where("user_id = ? and mj_id in (?)", userId, mjIds).Find(&mj).Error
	if err != nil {
		return nil
	}
	return mj
}

func GetMjByuId(id int) *Midjourney {
	var mj *Midjourney
	var err error
	err = DB.Where("id = ?", id).First(&mj).Error
	if err != nil {
		return nil
	}
	return mj
}

func UpdateProgress(id int, progress string) error {
	return DB.Model(&Midjourney{}).Where("id = ?", id).Update("progress", progress).Error
}

func (midjourney *Midjourney) Insert() error {
	var err error
	err = DB.Create(midjourney).Error
	return err
}

func (midjourney *Midjourney) Update() error {
	var err error
	err = DB.Save(midjourney).Error
	return err
}

// UpdateWithStatus applies a poll result to the row as it was observed.
// Comparing the finish time also lets a provider replace an ambiguous legacy
// failure while preventing an older poll from overwriting a verified failure.
func (midjourney *Midjourney) UpdateWithStatus(ctx context.Context, previous *Midjourney) (bool, error) {
	result := DB.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Model(midjourney).Where("COALESCE(status, '') = ? AND COALESCE(finish_time, 0) = ? AND COALESCE(fail_reason, '') = ?",
		previous.Status, previous.FinishTime, previous.FailReason).Select("*").Updates(midjourney)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

func MjBulkUpdate(mjIds []string, params map[string]any) error {
	return DB.Model(&Midjourney{}).
		Where("mj_id in (?)", mjIds).
		Updates(params).Error
}

func MjBulkUpdateByTaskIds(taskIDs []int, params map[string]any) error {
	return DB.Model(&Midjourney{}).
		Where("id in (?)", taskIDs).
		Updates(params).Error
}

// CountAllTasks returns total midjourney tasks for admin query
func CountAllTasks(queryParams TaskQueryParams) int64 {
	var total int64
	query := DB.Model(&Midjourney{})
	if queryParams.ChannelID != "" {
		query = query.Where("channel_id = ?", queryParams.ChannelID)
	}
	if queryParams.MjID != "" {
		query = query.Where("mj_id = ?", queryParams.MjID)
	}
	if queryParams.StartTimestamp != "" {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != "" {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}
	_ = query.Count(&total).Error
	return total
}

// CountAllUserTask returns total midjourney tasks for user
func CountAllUserTask(userId int, queryParams TaskQueryParams) int64 {
	var total int64
	query := DB.Model(&Midjourney{}).Where("user_id = ?", userId)
	if queryParams.MjID != "" {
		query = query.Where("mj_id = ?", queryParams.MjID)
	}
	if queryParams.StartTimestamp != "" {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != "" {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}
	_ = query.Count(&total).Error
	return total
}
