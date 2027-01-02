package controller

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/gin-gonic/gin"
)

const (
	midjourneyLogTag         = "module=midjourney"
	midjourneyWalletPageSize = 100
)

func UpdateMidjourneyTaskBulk() {
	ctx := context.Background()
	var cursor string
	for {
		time.Sleep(15 * time.Second)
		cursor = pollMidjourneyTasks(ctx, service.GetHttpClient(), cursor)
	}
}

func pollMidjourneyTasks(ctx context.Context, client *http.Client, cursor string) string {
	tasks, err := model.ListMidjourneyTasksToPoll(ctx)
	if err != nil {
		logger.LogError(ctx, midjourneyLogTag+" event=task_scan_failed")
	}
	walletTasks, err := model.ListMidjourneyWalletTasks(ctx, cursor, midjourneyWalletPageSize)
	if err != nil {
		logger.LogError(ctx, midjourneyLogTag+" event=wallet_scan_failed")
	} else if len(walletTasks) < midjourneyWalletPageSize {
		cursor = ""
	} else {
		cursor = walletTasks[len(walletTasks)-1].OperationID
	}
	seen := make(map[int]bool, len(tasks))
	for _, task := range tasks {
		seen[task.Id] = true
	}
	for _, pending := range walletTasks {
		task := pending.Task
		if task == nil {
			logger.LogWarn(ctx, fmt.Sprintf("%s event=wallet_task_missing operation=%s", midjourneyLogTag, pending.OperationID))
			continue
		}
		if task.TerminalOutcome() {
			reconcileMidjourneyTask(ctx, task)
		} else if !seen[task.Id] {
			seen[task.Id] = true
			tasks = append(tasks, task)
		}
	}

	byChannel := make(map[int]map[string][]*model.Midjourney)
	for _, task := range tasks {
		if task.MjId == "" {
			if task.Status != model.MidjourneyUnknown {
				updated := *task
				updated.Status = model.MidjourneyUnknown
				if saveMidjourneyPollResult(ctx, task, &updated, false) {
					logger.LogWarn(ctx, fmt.Sprintf("%s event=upstream_task_id_missing task=%d channel=%d", midjourneyLogTag, task.Id, task.ChannelId))
				}
			}
			continue
		}
		if byChannel[task.ChannelId] == nil {
			byChannel[task.ChannelId] = make(map[string][]*model.Midjourney)
		}
		byChannel[task.ChannelId][task.MjId] = append(byChannel[task.ChannelId][task.MjId], task)
	}
	for channelID, channelTasks := range byChannel {
		pollMidjourneyChannel(ctx, client, channelID, channelTasks)
	}
	return cursor
}

func pollMidjourneyChannel(ctx context.Context, client *http.Client, channelID int, tasks map[string][]*model.Midjourney) {
	channel, err := model.CacheGetChannel(channelID)
	if err != nil || channel.GetBaseURL() == "" {
		logger.LogWarn(ctx, fmt.Sprintf("%s event=channel_unavailable channel=%d", midjourneyLogTag, channelID))
		return
	}
	ids := make([]string, 0, len(tasks))
	for id := range tasks {
		ids = append(ids, id)
	}
	body, _ := common.Marshal(map[string][]string{"ids": ids})
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	url := strings.TrimRight(channel.GetBaseURL(), "/") + "/mj/task/list-by-condition"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("%s event=poll_request_invalid channel=%d", midjourneyLogTag, channelID))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("mj-api-secret", channel.Key)
	resp, err := client.Do(req)
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("%s event=poll_request_failed channel=%d", midjourneyLogTag, channelID))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		logger.LogWarn(ctx, fmt.Sprintf("%s event=poll_http_error channel=%d status=%d", midjourneyLogTag, channelID, resp.StatusCode))
		return
	}
	payload, err := io.ReadAll(resp.Body)
	var items []dto.MidjourneyDto
	if err != nil || common.Unmarshal(payload, &items) != nil {
		logger.LogWarn(ctx, fmt.Sprintf("%s event=poll_response_invalid channel=%d", midjourneyLogTag, channelID))
		return
	}
	counts := make(map[string]int, len(items))
	for _, item := range items {
		counts[item.MjId]++
	}
	for _, item := range items {
		if item.Status == "" || counts[item.MjId] != 1 {
			continue
		}
		for _, task := range tasks[item.MjId] {
			applyMidjourneyPollResult(ctx, task, item)
		}
	}
}

func applyMidjourneyPollResult(ctx context.Context, task *model.Midjourney, item dto.MidjourneyDto) {
	if task.TerminalOutcome() {
		return
	}
	updated := *task
	updated.Code = 1
	updated.Progress, updated.PromptEn, updated.State = item.Progress, item.PromptEn, item.State
	if item.SubmitTime > 0 {
		updated.SubmitTime = item.SubmitTime
	}
	updated.StartTime, updated.FinishTime = item.StartTime, item.FinishTime
	updated.ImageUrl, updated.VideoUrl = item.ImageUrl, item.VideoUrl
	updated.Status, updated.FailReason = item.Status, item.FailReason
	if item.Properties != nil {
		properties, _ := common.Marshal(item.Properties)
		updated.Properties = string(properties)
	}
	if item.Buttons != nil {
		buttons, _ := common.Marshal(item.Buttons)
		updated.Buttons = string(buttons)
	}
	updated.VideoUrls = ""
	if len(item.VideoUrls) > 0 {
		urls, _ := common.Marshal(item.VideoUrls)
		updated.VideoUrls = string(urls)
	}
	if updated.Status == model.MidjourneySuccess || updated.Status == model.MidjourneyFailure {
		updated.Progress = "100%"
		if updated.FinishTime <= 0 {
			updated.FinishTime = time.Now().UnixMilli()
		}
	}
	if updated != *task {
		saveMidjourneyPollResult(ctx, task, &updated, updated.TerminalOutcome())
	}
}

func saveMidjourneyPollResult(ctx context.Context, before, updated *model.Midjourney, terminal bool) bool {
	release := model.BeginSeatRelay(updated.UserId)
	if release == nil {
		return false
	}
	defer release()
	won, err := updated.UpdateWithStatus(ctx, before)
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("%s event=task_update_failed task=%d channel=%d", midjourneyLogTag, updated.Id, updated.ChannelId))
		return false
	}
	if !won || !terminal {
		return won
	}
	logger.LogInfo(ctx, fmt.Sprintf("%s event=task_terminal task=%d channel=%d status=%s", midjourneyLogTag, updated.Id, updated.ChannelId, updated.Status))
	if handled := settleMidjourneyTask(ctx, updated); handled || updated.Status != model.MidjourneyFailure {
		return true
	}
	paid := updated.LegacyPaidQuota
	if paid <= 0 {
		if updated.Quota > 0 {
			logger.LogWarn(ctx, fmt.Sprintf("%s event=legacy_charge_unconfirmed task=%d channel=%d", midjourneyLogTag, updated.Id, updated.ChannelId))
		}
		return true
	}
	// Legacy billing keeps the one-time refund behind the terminal update.
	if err := model.IncreaseUserQuota(updated.UserId, paid, true); err != nil {
		logger.LogError(ctx, fmt.Sprintf("%s event=legacy_refund_failed task=%d channel=%d", midjourneyLogTag, updated.Id, updated.ChannelId))
		return true
	}
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		UserId:    updated.UserId,
		LogType:   model.LogTypeRefund,
		ChannelId: updated.ChannelId,
		ModelName: service.CovertMjpActionToModelName(updated.Action),
		Quota:     paid,
		Other:     map[string]any{"midjourney_task_id": updated.Id, "reason": "构图失败"},
	})
	return true
}

func reconcileMidjourneyTask(ctx context.Context, task *model.Midjourney) {
	release := model.BeginSeatRelay(task.UserId)
	if release == nil {
		return
	}
	defer release()
	settleMidjourneyTask(ctx, task)
}

func settleMidjourneyTask(ctx context.Context, task *model.Midjourney) bool {
	handled, err := model.ReconcileMidjourneySeatWallet(ctx, task)
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("%s event=wallet_adjustment_pending task=%d channel=%d", midjourneyLogTag, task.Id, task.ChannelId))
	} else if handled {
		logger.LogInfo(ctx, fmt.Sprintf("%s event=wallet_task_reconciled task=%d channel=%d", midjourneyLogTag, task.Id, task.ChannelId))
	}
	return handled
}

func GetAllMidjourney(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)

	// 解析其他查询参数
	queryParams := model.TaskQueryParams{
		ChannelID:      c.Query("channel_id"),
		MjID:           c.Query("mj_id"),
		StartTimestamp: c.Query("start_timestamp"),
		EndTimestamp:   c.Query("end_timestamp"),
	}

	items := model.GetAllTasks(pageInfo.GetStartIdx(), pageInfo.GetPageSize(), queryParams)
	total := model.CountAllTasks(queryParams)

	if setting.MjForwardUrlEnabled {
		for i, midjourney := range items {
			midjourney.ImageUrl = system_setting.ServerAddress + "/mj/image/" + midjourney.MjId
			items[i] = midjourney
		}
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(items)
	common.ApiSuccess(c, pageInfo)
}

func GetUserMidjourney(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)

	userId := c.GetInt("id")

	queryParams := model.TaskQueryParams{
		MjID:           c.Query("mj_id"),
		StartTimestamp: c.Query("start_timestamp"),
		EndTimestamp:   c.Query("end_timestamp"),
	}

	items := model.GetAllUserTask(userId, pageInfo.GetStartIdx(), pageInfo.GetPageSize(), queryParams)
	total := model.CountAllUserTask(userId, queryParams)

	if setting.MjForwardUrlEnabled {
		for i, midjourney := range items {
			midjourney.ImageUrl = system_setting.ServerAddress + "/mj/image/" + midjourney.MjId
			items[i] = midjourney
		}
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(items)
	common.ApiSuccess(c, pageInfo)
}
