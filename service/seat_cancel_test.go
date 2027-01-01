package service

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestCancel499StrictDecision(t *testing.T) {
	for _, name := range []string{"small", "legacy", "legacy_chargeable", "late", "shadow", "accepted", "retry", "mixed", "media", "missing", "extra", "error", "missing_seal", "negative", "wrong_account", "wrong_c2", "model"} {
		t.Run(name, func(t *testing.T) {
			b, r := usageV1(t)
			b.Wallet.State = model.WalletUnknown
			r.Started = time.Now().Add(-8 * time.Minute).UnixMilli()
			r.Finished = r.Started + 12000
			p := &r.Parts[0]
			p.At = r.Finished
			p.Terminal = "downstream_cancelled_499"
			p.Usage = nil
			p.Cancel = &cancelProof{Status: 499, Source: "stream_499_v1", Output: new(int64), Reasoning: new(int64), Media: new(bool), Extras: new(bool)}
			*p.Cancel.Output = 77
			snap := frozenUsagePrice{Version: 1, Automatic: true}
			switch name {
			case "legacy":
				p.Cancel.Source = "legacy_usage_499"
			case "legacy_chargeable":
				p.Cancel.Source = "legacy_usage_499"
				snap.WebSearch = &webSearchSnapshot{}
			case "late":
				r.Finished = time.Now().UnixMilli()
			case "shadow":
				snap.Automatic = false
			case "accepted":
				b.Wallet.State = model.WalletAccepted
			case "retry":
				b.Attempts = append(b.Attempts, b.Attempts[0])
			case "mixed":
				p.Usage = &c2Usage{}
			case "media":
				*p.Cancel.Media = true
			case "missing":
				p.Cancel.Reasoning = nil
			case "extra":
				*p.Cancel.Extras = true
			case "error":
				p.Cancel.Status = 503
			case "missing_seal":
				r.Finished = 0
			case "negative":
				*p.Cancel.Output = -1
			case "wrong_account":
				*p.AccountID = 0
			case "wrong_c2":
				b.Attempts[0].C2RequestID = "mismatch"
			case "model":
				p.Model = "other"
			}
			data, err := common.Marshal(snap)
			require.NoError(t, err)
			b.Attempts[0].Price = string(data)
			d := evaluateV1(b, r)
			if name == "small" || name == "legacy" {
				require.NotNil(t, d.Cancel)
				require.Equal(t, model.CancelAwaitUsage, d.Disposition)
				require.Zero(t, d.Entry.Quota)
			} else {
				require.Nil(t, d.Cancel)
				require.Equal(t, "pending", d.Disposition)
			}
		})
	}
}

func TestCancel499WithAuthoritativeCompletion(t *testing.T) {
	b, r := usageV1(t)
	b.Wallet.State = model.WalletUnknown
	// Downstream gone at the end of a successful request; the signed
	// upstream usage is still billable with the frozen price.
	exact := evaluateV1(b, r)
	require.Equal(t, model.WalletSettled, exact.Disposition)
	require.Positive(t, exact.Entry.Quota)
	r.Parts[0].Usage.Source = "estimated"
	require.Equal(t, "pending", evaluateV1(b, r).Disposition)
}

func TestScope4OldAcceptedCancellation(t *testing.T) {
	for _, state := range []string{model.WalletAccepted, model.WalletDispatching, model.WalletUnknown} {
		b, r := usageV1(t)
		b.Wallet.State = state
		b.Wallet.CreatedAt = time.Now().Add(-2 * time.Hour).Unix()
		b.Wallet.ReservedQuota = 5000
		r.Started = b.Wallet.CreatedAt * 1000
		r.Finished = r.Started + 3000
		p := &r.Parts[0]
		p.At = r.Finished
		p.Terminal = "downstream_cancelled_499"
		p.Usage = nil
		p.Cancel = &cancelProof{Status: 499, Source: "stream_499_v1", Output: new(int64), Reasoning: new(int64), Media: new(bool), Extras: new(bool)}
		raw, _ := common.Marshal(frozenUsagePrice{Version: 1, Automatic: true})
		b.Attempts[0].Price = string(raw)
		result := map[usageKey]usageRoot{keyOf(b.Attempts[0]): r}
		d := decideUsage(b, result)
		archive := archiveClass(b, result)
		t.Logf("state=%s decision=%s has_cancel=%t archive=%q", state, d.Disposition, d.Cancel != nil, archive)
		if d.Cancel == nil && archive == "" {
			t.Error("no hold release path")
		}
	}
}
