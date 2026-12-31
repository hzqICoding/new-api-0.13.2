package service

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
)

func TestCancel499HistoricalNoForward(t *testing.T) {
	for _, name := range []string{"local429", "before_enable", "recent", "forwarded", "active", "mixed", "shadow", "still_billed", "bad_link"} {
		t.Run(name, func(t *testing.T) {
			b, r := usageV1(t)
			a := &b.Attempts[0]
			a.Price = `{"Version":1,"Automatic":true}`
			b.Wallet.State = model.WalletUnknown
			r.LegacyNoForward = true
			r.Started = time.Now().Add(-10 * time.Minute).UnixMilli()
			r.Finished = r.Started + 201
			p := &r.Parts[0]
			*p.Free = true
			*p.Forwarded = false
			*p.Seq = 0
			*p.AccountID = 0
			p.At = r.Finished
			p.Terminal = "not_forwarded"
			p.Usage = nil
			switch name {
			case "before_enable":
				r.Started = model.CancelStartMS - 1
			case "recent":
				r.Finished = time.Now().UnixMilli()
			case "forwarded":
				*p.Forwarded = true
			case "active":
				b.Wallet.State = model.WalletAccepted
			case "mixed":
				p.Cancel = &cancelProof{}
			case "shadow":
				a.Price = `{"Version":1,"Automatic":false}`
			case "still_billed":
				p.Usage = &c2Usage{}
			case "bad_link":
				a.C2RequestID = "other"
			}
			d := evaluateV1(b, r)
			if name == "local429" {
				require.Equal(t, model.WalletRefunded, d.Disposition)
			} else {
				require.Equal(t, "pending", d.Disposition)
			}
		})
	}
}
