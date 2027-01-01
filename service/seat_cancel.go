package service

import (
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// Omitted fields are never evidence of zero. Cancelled is distinct from
// both a normal upstream usage terminal and a not-forwarded receipt.
type cancelProof struct {
	Source    string `json:"source"`
	Status    int    `json:"status"`
	Output    *int64 `json:"output_estimate"`
	Reasoning *int64 `json:"reasoning_estimate"`
	Media     *bool  `json:"media"`
	Extras    *bool  `json:"extra_meters"`
}

func cancelDecision(b model.SeatUsageBatch, root usageRoot, part c2Part, now time.Time) *model.CancelDecision {
	if !model.CanReviewCancellation(&b.Wallet, now) || len(b.Attempts) != 1 || part.Terminal != "downstream_cancelled_499" || part.Usage != nil ||
		*part.Free || !*part.Forwarded || *part.Seq != 1 || *part.AccountID <= 0 || (part.Protocol != "responses" && part.Protocol != "chat") ||
		!usageModelMatches(b.Attempts[0], part) || root.Started < model.CancelStartMS || root.Finished > now.UnixMilli()-300000 {
		return nil
	}
	c := part.Cancel
	if c == nil || c.Status != 499 || c.Media == nil || *c.Media || c.Extras == nil || *c.Extras ||
		c.Output == nil || c.Reasoning == nil || *c.Output < 0 || *c.Reasoning < 0 ||
		(c.Source != "stream_499_v1" && c.Source != "legacy_usage_499") {
		return nil
	}
	a := b.Attempts[0]
	var price frozenUsagePrice
	if common.UnmarshalJsonStr(a.Price, &price) != nil || price.Version != 1 || !price.Automatic ||
		price.ExtraMeters || price.ExtraMeterReason != "" || len(price.Price.OtherRatios) > 0 {
		return nil
	}
	if c.Source == "legacy_usage_499" {
		// This is a capped legacy concession, never evidence that a declared
		// tool executed for free. commitCancel rechecks the frozen price under
		// the wallet lock and further caps static tool declarations at 300.
		if part.Protocol != "responses" || price.WebSearch != nil && (price.WebSearch.Price == nil || *price.WebSearch.Price < 0) {
			return nil
		}
	}
	return &model.CancelDecision{Source: c.Source, Output: *c.Output, Reasoning: *c.Reasoning, StartedMS: root.Started, FinishedMS: root.Finished}
}
