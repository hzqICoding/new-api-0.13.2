package model

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type channelCacheSnapshot struct {
	routes        map[string]map[string][]int
	byID          map[int]*Channel // includes disabled channels
	lastSuccess   time.Time
	refreshFailed bool
}

const channelCacheTag = "[channel_cache]"

var (
	errChannelCacheSuperseded = errors.New("superseded")
	channelSyncLock           sync.RWMutex
	channelCache              channelCacheSnapshot // nil maps until the first successful load
	channelCacheVersion       uint64
	channelStatusPending      bool
)

type ChannelCacheReadiness struct {
	Initialized   bool
	LastSuccess   time.Time
	RefreshFailed bool
}

// GetChannelCacheReadiness returns the state of the published routing snapshot.
func GetChannelCacheReadiness() ChannelCacheReadiness {
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	return ChannelCacheReadiness{
		Initialized:   !channelCache.lastSuccess.IsZero(),
		LastSuccess:   channelCache.lastSuccess,
		RefreshFailed: channelCache.refreshFailed,
	}
}

func nextChannelCacheVersion() uint64 {
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	channelCacheVersion++
	return channelCacheVersion
}

func InitChannelCache() (err error) {
	if !common.MemoryCacheEnabled {
		return nil
	}
	stage := "start"
	var version uint64
	defer func() {
		if recover() != nil {
			// A panic value or driver error can contain credentials. Only emit internal codes.
			err = errors.New("panic")
		}
		if err != nil {
			if version != 0 && !errors.Is(err, errChannelCacheSuperseded) {
				channelSyncLock.Lock()
				if version == channelCacheVersion {
					channelCache.refreshFailed = true
				}
				channelSyncLock.Unlock()
			}
			common.SysError(fmt.Sprintf("%s event=refresh_failed version=%d stage=%s code=%s", channelCacheTag, version, stage, err))
		}
	}()

	// Another refresh or an immediate status change supersedes this read.
	version = nextChannelCacheVersion()

	stage = "begin"
	var channels []*Channel
	var abilities []Ability
	opts := &sql.TxOptions{}
	switch DB.Dialector.Name() {
	case "mysql", "postgres":
		// PostgreSQL defaults to READ COMMITTED. Both selects must see one snapshot.
		opts.Isolation, opts.ReadOnly = sql.LevelRepeatableRead, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := DB.WithContext(ctx).Session(&gorm.Session{Logger: logger.Discard})
	err = db.Transaction(func(tx *gorm.DB) error {
		stage = "channels"
		if e := tx.Find(&channels).Error; e != nil {
			return e
		}
		stage = "abilities"
		if e := tx.Select("channel_id", "group", "model", "enabled").Find(&abilities).Error; e != nil {
			return e
		}
		stage = "commit"
		return nil
	}, opts)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return errors.New("timeout")
		}
		return errors.New("database_error")
	}
	stage = "build"
	next, err := buildChannelCache(channels, abilities)
	if err != nil {
		return err
	}
	stage = "publish"
	if err := publishChannelCache(version, next); err != nil {
		return err
	}
	common.SysLog(fmt.Sprintf("%s event=refreshed version=%d channels=%d groups=%d", channelCacheTag, version, len(channels), len(next.routes)))
	return nil
}

func buildChannelCache(channels []*Channel, abilities []Ability) (channelCacheSnapshot, error) {
	next := channelCacheSnapshot{
		byID:   make(map[int]*Channel, len(channels)),
		routes: make(map[string]map[string][]int),
	}
	type route struct {
		id           int
		group, model string
	}
	enabled := make(map[route]bool, len(abilities))
	for _, ch := range channels {
		if ch == nil || ch.Id <= 0 || next.byID[ch.Id] != nil {
			return channelCacheSnapshot{}, errors.New("invalid_channel")
		}
		if ch.ChannelInfo.IsMultiKey {
			ch.Keys = ch.GetKeys()
		}
		next.byID[ch.Id] = ch
	}
	for _, ability := range abilities {
		if !ability.Enabled {
			// Deleted disabled channels can leave disabled ability rows behind.
			continue
		}
		ch := next.byID[ability.ChannelId]
		if ch == nil {
			return channelCacheSnapshot{}, fmt.Errorf("unknown_channel channel_id=%d", ability.ChannelId)
		}
		if ch.Status == common.ChannelStatusEnabled {
			enabled[route{ch.Id, ability.Group, ability.Model}] = false
		}
	}
	for _, ch := range channels {
		if ch.Status != common.ChannelStatusEnabled {
			continue
		}
		models := strings.Split(ch.Models, ",")
		for _, group := range strings.Split(ch.Group, ",") {
			if strings.TrimSpace(group) == "" {
				return channelCacheSnapshot{}, fmt.Errorf("invalid_group channel_id=%d", ch.Id)
			}
			if next.routes[group] == nil {
				next.routes[group] = make(map[string][]int)
			}
			for _, model := range models {
				key := route{ch.Id, group, model}
				seen, ok := enabled[key]
				if !ok {
					return channelCacheSnapshot{}, fmt.Errorf("missing_ability channel_id=%d", ch.Id)
				}
				if !seen {
					next.routes[group][model] = append(next.routes[group][model], ch.Id)
					enabled[key] = true
				}
			}
		}
	}
	for key, seen := range enabled {
		if !seen {
			return channelCacheSnapshot{}, fmt.Errorf("unexpected_ability channel_id=%d", key.id)
		}
	}
	for _, routes := range next.routes {
		for _, ids := range routes {
			sort.Slice(ids, func(i, j int) bool {
				return next.byID[ids[i]].GetPriority() > next.byID[ids[j]].GetPriority()
			})
		}
	}
	return next, nil
}

func publishChannelCache(version uint64, next channelCacheSnapshot) error {
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	if channelStatusPending || version != channelCacheVersion {
		return errChannelCacheSuperseded
	}
	// The polling cursor is protected by channelSyncLock. Never acquire a
	// polling mutex here: ManageMultiKeys can already hold it during refresh.
	for id, ch := range next.byID {
		if old := channelCache.byID[id]; old != nil && old.ChannelInfo.IsMultiKey &&
			old.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling &&
			ch.ChannelInfo.IsMultiKey && ch.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
			ch.ChannelInfo.MultiKeyPollingIndex = old.ChannelInfo.MultiKeyPollingIndex
		}
	}
	next.lastSuccess = time.Now().UTC()
	next.refreshFailed = false
	channelCache = next
	return nil
}

func SyncChannelCache(frequency int) {
	syncChannelCache(func() bool {
		time.Sleep(time.Duration(frequency) * time.Second)
		return true
	})
}

func syncChannelCache(wait func() bool) {
	for wait() {
		// InitChannelCache logs each failed round. Keep serving the previous snapshot.
		_ = InitChannelCache()
	}
}

func GetRandomSatisfiedChannel(group string, model string, retry int) (*Channel, error) {
	// if memory cache is disabled, get channel directly from database
	if !common.MemoryCacheEnabled {
		return GetChannel(group, model, retry)
	}

	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	// First, try to find channels with the exact model name.
	channels := channelCache.routes[group][model]

	// If no channels found, try to find channels with the normalized model name.
	if len(channels) == 0 {
		normalizedModel := ratio_setting.FormatMatchingModelName(model)
		channels = channelCache.routes[group][normalizedModel]
	}

	if len(channels) == 0 {
		return nil, nil
	}

	if len(channels) == 1 {
		if channel, ok := channelCache.byID[channels[0]]; ok {
			return channel, nil
		}
		return nil, fmt.Errorf("数据库一致性错误，渠道# %d 不存在，请联系管理员修复", channels[0])
	}

	uniquePriorities := make(map[int]bool)
	for _, channelId := range channels {
		if channel, ok := channelCache.byID[channelId]; ok {
			uniquePriorities[int(channel.GetPriority())] = true
		} else {
			return nil, fmt.Errorf("数据库一致性错误，渠道# %d 不存在，请联系管理员修复", channelId)
		}
	}
	var sortedUniquePriorities []int
	for priority := range uniquePriorities {
		sortedUniquePriorities = append(sortedUniquePriorities, priority)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(sortedUniquePriorities)))

	if retry >= len(uniquePriorities) {
		retry = len(uniquePriorities) - 1
	}
	targetPriority := int64(sortedUniquePriorities[retry])

	// get the priority for the given retry number
	var sumWeight = 0
	var targetChannels []*Channel
	for _, channelId := range channels {
		if channel, ok := channelCache.byID[channelId]; ok {
			if channel.GetPriority() == targetPriority {
				sumWeight += channel.GetWeight()
				targetChannels = append(targetChannels, channel)
			}
		} else {
			return nil, fmt.Errorf("数据库一致性错误，渠道# %d 不存在，请联系管理员修复", channelId)
		}
	}

	if len(targetChannels) == 0 {
		return nil, errors.New(fmt.Sprintf("no channel found, group: %s, model: %s, priority: %d", group, model, targetPriority))
	}

	// smoothing factor and adjustment
	smoothingFactor := 1
	smoothingAdjustment := 0

	if sumWeight == 0 {
		// when all channels have weight 0, set sumWeight to the number of channels and set smoothing adjustment to 100
		// each channel's effective weight = 100
		sumWeight = len(targetChannels) * 100
		smoothingAdjustment = 100
	} else if sumWeight/len(targetChannels) < 10 {
		// when the average weight is less than 10, set smoothing factor to 100
		smoothingFactor = 100
	}

	// Calculate the total weight of all channels up to endIdx
	totalWeight := sumWeight * smoothingFactor

	// Generate a random value in the range [0, totalWeight)
	randomWeight := rand.Intn(totalWeight)

	// Find a channel based on its weight
	for _, channel := range targetChannels {
		randomWeight -= channel.GetWeight()*smoothingFactor + smoothingAdjustment
		if randomWeight < 0 {
			return channel, nil
		}
	}
	// return null if no channel is not found
	return nil, errors.New("channel not found")
}

func CacheGetChannel(id int) (*Channel, error) {
	if !common.MemoryCacheEnabled {
		return GetChannelById(id, true)
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	c, ok := channelCache.byID[id]
	if !ok {
		return nil, fmt.Errorf("渠道# %d，已不存在", id)
	}
	return c, nil
}

func CacheGetChannelInfo(id int) (*ChannelInfo, error) {
	if !common.MemoryCacheEnabled {
		channel, err := GetChannelById(id, true)
		if err != nil {
			return nil, err
		}
		return &channel.ChannelInfo, nil
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	c, ok := channelCache.byID[id]
	if !ok {
		return nil, fmt.Errorf("渠道# %d，已不存在", id)
	}
	info := c.ChannelInfo
	return &info, nil
}

// UpdateChannelStatus disables routing before the database write. A read
// started during that interval can also contain the old status, even if it
// finishes after commit. channelStatusLock serializes these writes.
func setChannelStatusPending(pending bool) {
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	channelStatusPending = pending
	channelCacheVersion++
}

func cloneChannelInfo(info ChannelInfo) ChannelInfo {
	info.MultiKeyStatusList = maps.Clone(info.MultiKeyStatusList)
	info.MultiKeyDisabledReason = maps.Clone(info.MultiKeyDisabledReason)
	info.MultiKeyDisabledTime = maps.Clone(info.MultiKeyDisabledTime)
	return info
}

// Readers may still hold the previous channel. Replace it instead of mutating
// its status or key maps in place. Only a complete refresh adds new routes.
func updateCachedChannel(id int, update func(*Channel)) {
	if !common.MemoryCacheEnabled {
		return
	}
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	channelCacheVersion++
	if old := channelCache.byID[id]; old != nil {
		ch := *old
		update(&ch)
		channelCache.byID[id] = &ch
		if ch.Status != common.ChannelStatusEnabled {
			removeChannelRoutesLocked(map[int]bool{id: true})
		}
	}
}

func removeChannelRoutesLocked(ids map[int]bool) {
	for _, routes := range channelCache.routes {
		for model, channels := range routes {
			routes[model] = slices.DeleteFunc(channels, func(id int) bool { return ids[id] })
		}
	}
}

func CacheUpdateChannelStatus(id int, status int) {
	updateCachedChannel(id, func(ch *Channel) { ch.Status = status })
}

func CacheUpdateChannel(channel *Channel) {
	if channel == nil {
		return
	}
	updateCachedChannel(channel.Id, func(ch *Channel) {
		*ch = *channel
		ch.ChannelInfo = cloneChannelInfo(channel.ChannelInfo)
	})
}

// A failed follow-up refresh must not re-expose revoked keys on an otherwise
// enabled channel. Group and model routing still comes from a full refresh.
func cacheChannelEdit(channel *Channel) {
	if !common.MemoryCacheEnabled {
		return
	}
	var keys []string
	if channel.ChannelInfo.IsMultiKey && channel.Key != "" {
		keys = channel.GetKeys()
	}
	updateCachedChannel(channel.Id, func(ch *Channel) {
		if channel.Status != 0 && channel.Status != common.ChannelStatusEnabled {
			ch.Status = channel.Status
		}
		if channel.ChannelInfo.IsMultiKey {
			cursor := ch.ChannelInfo.MultiKeyPollingIndex
			ch.ChannelInfo = cloneChannelInfo(channel.ChannelInfo)
			ch.ChannelInfo.MultiKeyPollingIndex = cursor
			if keys != nil {
				ch.Key = channel.Key
				ch.Keys = keys
			}
		}
	})
}

func cacheRemoveChannels(ids []int, deleted bool) {
	if !common.MemoryCacheEnabled || len(ids) == 0 {
		return
	}
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	channelCacheVersion++
	removed := make(map[int]bool, len(ids))
	for _, id := range ids {
		removed[id] = true
		if deleted {
			delete(channelCache.byID, id)
		} else if old := channelCache.byID[id]; old != nil {
			ch := *old
			ch.Status = common.ChannelStatusManuallyDisabled
			channelCache.byID[id] = &ch
		}
	}
	removeChannelRoutesLocked(removed)
}

// Keep the current cursor even when a refresh replaced the selected pointer
// between choosing a channel and picking its key.
func updateChannelPollingCursor(channel *Channel, index int) {
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	channel.ChannelInfo.MultiKeyPollingIndex = index
	if current := channelCache.byID[channel.Id]; current != nil &&
		current.ChannelInfo.IsMultiKey && current.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
		current.ChannelInfo.MultiKeyPollingIndex = index
	}
}
