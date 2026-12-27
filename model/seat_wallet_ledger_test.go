package model

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const walletTestGroup = "cptm-ledger"

func walletTestDB(t *testing.T, path string, seed bool) SeatWalletOperation {
	t.Helper()
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "true")
	t.Setenv("LOG_SQL_DSN", "")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	oldDB, oldLog, oldBatch := DB, LOG_DB, common.BatchUpdateEnabled
	DB, LOG_DB, common.BatchUpdateEnabled = db, db, true
	t.Cleanup(func() { DB, LOG_DB, common.BatchUpdateEnabled = oldDB, oldLog, oldBatch; _ = conn.Close() })
	if seed {
		require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &Channel{}, &Log{}, &SeatTransferOperation{}, &Task{}, &Midjourney{}, &QuotaData{}))
		require.NoError(t, MigrateSeatWallet(db))
		require.NoError(t, db.Create(&User{Id: 701, Group: walletTestGroup, Username: "fixture", Quota: 1000000, Status: common.UserStatusEnabled}).Error)
		for _, id := range []int{702, 703} {
			require.NoError(t, db.Create(&Token{Id: id, Key: fmt.Sprintf("fixture-%d", id), UserId: 701, Group: walletTestGroup, Status: common.TokenStatusEnabled, RemainQuota: 300000, UnlimitedQuota: id == 702}).Error)
		}
		require.NoError(t, db.Create(&Channel{Id: 704, Name: "fixture", Status: 1}).Error)
	}
	return SeatWalletOperation{ID: strings.Repeat("a", 64), Fingerprint: strings.Repeat("b", 64), UserID: 701, TokenID: 702, SeatGroup: walletTestGroup, ModelName: "synthetic", RequestID: "request-id", ReservedQuota: 100000}
}

func walletAssert(t *testing.T, cost, used, logs int) {
	t.Helper()
	var u User
	var tok Token
	var ch Channel
	var n int64
	require.NoError(t, DB.First(&u, 701).Error)
	require.NoError(t, DB.First(&tok, 702).Error)
	require.NoError(t, DB.First(&ch, 704).Error)
	require.NoError(t, DB.Model(&Log{}).Where("type = ?", LogTypeConsume).Count(&n).Error)
	require.Equal(t, 1000000-cost, u.Quota)
	require.Equal(t, cost, tok.UsedQuota)
	require.Equal(t, 300000-cost, tok.RemainQuota)
	require.Equal(t, used, u.UsedQuota)
	require.Equal(t, logs, u.RequestCount)
	require.EqualValues(t, used, ch.UsedQuota)
	require.EqualValues(t, logs, n)
	var batch seatTransferQuotaChanges
	for _, k := range []int{BatchUpdateTypeUserQuota, BatchUpdateTypeTokenQuota, BatchUpdateTypeUsedQuota, BatchUpdateTypeRequestCount, BatchUpdateTypeChannelUsedQuota} {
		for _, id := range []int{701, 702, 704} {
			require.Zero(t, batch.read(k, id))
		}
	}
}

func TestDurableWalletTransitions(t *testing.T) {
	op := walletTestDB(t, ":memory:", true)
	ctx := t.Context()
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.ErrorIs(t, BeginSeatWallet(ctx, op), ErrWalletReplay)
	walletAssert(t, 100000, 0, 0)
	for range 2 {
		require.NoError(t, ResizeSeatWallet(ctx, op.ID, 100000, 150000))
	}
	walletAssert(t, 150000, 0, 0)
	for range 2 {
		require.NoError(t, ResizeSeatWallet(ctx, op.ID, 150000, 100000))
	}
	walletAssert(t, 100000, 0, 0)
	for _, stage := range []string{WalletDispatching, WalletReserved, WalletDispatching, WalletAccepted} {
		require.NoError(t, MarkSeatWallet(ctx, op.ID, stage, 704))
	}
	require.ErrorIs(t, RefundSeatWallet(ctx, op.ID), ErrWalletConflict)
	for range 3 {
		require.NoError(t, FinalizeSeatWallet(ctx, op.ID, 80000, &Log{Quota: 80000, ChannelId: 704, Other: "{}"}))
	}
	require.ErrorIs(t, FinalizeSeatWallet(ctx, op.ID, 80001, nil), ErrWalletConflict)
	require.ErrorIs(t, ResolveSeatWallet(ctx, op.ID, "refund", 0), ErrWalletConflict)
	walletAssert(t, 80000, 80000, 1)
	report, err := SeatWalletAudit(ctx)
	require.NoError(t, err)
	require.Equal(t, SeatWalletReport{Settled: 1, SettledQuota: 80000}, report)
	require.NoError(t, DB.Model(&Log{}).Where("user_id = ?", 701).Update("quota", 1).Error)
	report, err = SeatWalletAudit(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, report.LogMismatch)
}

func TestDurableWalletConcurrentAndConflict(t *testing.T) {
	op := walletTestDB(t, ":memory:", true)
	ctx := t.Context()
	var wg sync.WaitGroup
	var accepted, replayed, settled atomic.Int32
	for range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch err := BeginSeatWallet(ctx, op); {
			case err == nil:
				accepted.Add(1)
			case errors.Is(err, ErrWalletReplay):
				replayed.Add(1)
			default:
				t.Errorf("begin: %v", err)
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, accepted.Load())
	require.EqualValues(t, 23, replayed.Load())
	for _, change := range []func(*SeatWalletOperation){
		func(o *SeatWalletOperation) { o.TokenID++ }, func(o *SeatWalletOperation) { o.Fingerprint = strings.Repeat("c", 64) },
		func(o *SeatWalletOperation) { o.SeatGroup = "cptm-other" }, func(o *SeatWalletOperation) { o.ModelName = "different" },
	} {
		conflict := op
		change(&conflict)
		require.ErrorIs(t, BeginSeatWallet(ctx, conflict), ErrWalletConflict)
	}
	for range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := FinalizeSeatWallet(ctx, op.ID, 125000, &Log{Quota: 125000, ChannelId: 704}); err == nil {
				settled.Add(1)
			} else {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 24, settled.Load())
	walletAssert(t, 125000, 125000, 1)
}

func TestDurableWalletFailureAndFencing(t *testing.T) {
	op := walletTestDB(t, ":memory:", true)
	ctx := t.Context()
	prior := currentWriter.Load()
	t.Cleanup(func() { currentWriter.Store(prior) })
	currentWriter.Store(&writerFence{valid: func() bool { return true }, check: func(context.Context, gorm.ConnPool) error { return ErrWriterUnavailable }})
	require.ErrorIs(t, BeginSeatWallet(ctx, op), ErrWriterUnavailable)
	currentWriter.Store(prior)
	walletAssert(t, 0, 0, 0)
	op.TokenID = 703
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.ErrorIs(t, ResizeSeatWallet(ctx, op.ID, 100000, 300001), ErrWalletToken)
	require.NoError(t, RefundSeatWallet(ctx, op.ID))
	require.NoError(t, RefundSeatWallet(ctx, op.ID))
	walletAssert(t, 0, 0, 0)
	op.ID = strings.Repeat("d", 64)
	op.TokenID = 702
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.NoError(t, DB.Exec("CREATE TRIGGER fail_log BEFORE INSERT ON logs BEGIN SELECT RAISE(ABORT, 'fail'); END").Error)
	require.Error(t, FinalizeSeatWallet(ctx, op.ID, 123456, &Log{Quota: 123456, ChannelId: 704}))
	walletAssert(t, 100000, 0, 0)
	require.NoError(t, DB.Exec("DROP TRIGGER fail_log").Error)
	require.NoError(t, ResolveSeatWallet(ctx, op.ID, "unknown", 0))
	require.ErrorIs(t, RefundSeatWallet(ctx, op.ID), ErrWalletConflict)
	require.NoError(t, ResolveSeatWallet(ctx, op.ID, "refund", 0))
	walletAssert(t, 0, 0, 0)
	t.Setenv("LOG_SQL_DSN", "independent")
	require.ErrorIs(t, BeginSeatWallet(ctx, op), ErrWalletUnavailable)
}

func TestDurableWalletBlocksTransferAndOtherKey(t *testing.T) {
	prior := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() { common.IsMasterNode = prior })
	op := walletTestDB(t, ":memory:", true)
	ctx := t.Context()
	op.Exclusive = true
	require.NoError(t, BeginSeatWallet(ctx, op))
	other := op
	other.TokenID = 703
	other.ID = strings.Repeat("f", 64)
	other.Exclusive = false
	require.ErrorIs(t, BeginSeatWallet(ctx, other), ErrWalletBusy)
	require.NoError(t, ResolveSeatWallet(ctx, op.ID, "unknown", 0))
	pending, err := PendingSeatWalletOperations(ctx, 100)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, op.ID, pending[0].ID)
	prep := SeatTransferInput{OperationID: strings.Repeat("a", 32), Action: "prepare", SourceGroup: op.SeatGroup, TargetGroup: "cptm-other", TokenIDs: []int{702}}
	_, err = AdminSeatTransfer(701, 9, common.RoleAdminUser, prep)
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	require.NoError(t, ResolveSeatWallet(ctx, op.ID, "refund", 0))
	require.NoError(t, BeginSeatWallet(ctx, other))
	require.NoError(t, RefundSeatWallet(ctx, other.ID))
	var count int64
	require.NoError(t, DB.Model(&SeatWalletOperation{}).Where("user_id = ? AND state NOT IN ?", 701, []string{WalletSettled, WalletRefunded}).Count(&count).Error)
	require.Zero(t, count)
}

// A real separate process is killed after a durable checkpoint, or inside
// the transaction after the log insert. No deferred cleanup can run.
func TestDurableWalletCrashProcess(t *testing.T) {
	if phase := os.Getenv("TEST_WALLET_KILL_PHASE"); phase != "" {
		op := walletTestDB(t, os.Getenv("TEST_WALLET_DB"), true)
		ctx := t.Context()
		pause := func() { fmt.Println("wallet-checkpoint"); time.Sleep(90 * time.Second); os.Exit(10) }
		require.NoError(t, BeginSeatWallet(ctx, op))
		if phase == "reserved" {
			pause()
		}
		if phase == "refund" {
			require.NoError(t, RefundSeatWallet(ctx, op.ID))
			pause()
		}
		require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704))
		if phase == "sending" {
			pause()
		}
		require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletAccepted, 704))
		if phase == "accepted" {
			pause()
		}
		if phase == "mid-commit" {
			require.NoError(t, DB.Callback().Create().After("gorm:create").Register("fixture:kill", func(tx *gorm.DB) {
				if tx.Statement.Table == "logs" {
					pause()
				}
			}))
		}
		require.NoError(t, FinalizeSeatWallet(ctx, op.ID, 77000, &Log{Quota: 77000, ChannelId: 704}))
		pause()
		return
	}
	for _, phase := range []string{"reserved", "sending", "accepted", "mid-commit", "committed", "refund"} {
		t.Run(phase, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "wallet.sqlite")
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDurableWalletCrashProcess$")
			cmd.Env = append(os.Environ(), "TEST_WALLET_KILL_PHASE="+phase, "TEST_WALLET_DB="+file)
			out, err := cmd.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())
			scanner := bufio.NewScanner(out)
			reached := false
			for scanner.Scan() {
				if scanner.Text() == "wallet-checkpoint" {
					reached = true
					break
				}
			}
			if reached {
				require.NoError(t, cmd.Process.Kill())
			}
			require.Error(t, cmd.Wait())
			require.True(t, reached)
			op := walletTestDB(t, file, false)
			require.ErrorIs(t, BeginSeatWallet(ctx, op), ErrWalletReplay)
			switch phase {
			case "committed":
				for range 3 {
					require.NoError(t, FinalizeSeatWallet(ctx, op.ID, 77000, nil))
				}
				walletAssert(t, 77000, 77000, 1)
			case "refund":
				require.NoError(t, RefundSeatWallet(ctx, op.ID))
				walletAssert(t, 0, 0, 0)
			default:
				walletAssert(t, 100000, 0, 0)
				require.NoError(t, ResolveSeatWallet(ctx, op.ID, "unknown", 0))
				if phase == "reserved" {
					require.NoError(t, ResolveSeatWallet(ctx, op.ID, "refund", 0))
					walletAssert(t, 0, 0, 0)
				} else {
					for range 2 {
						require.NoError(t, ResolveSeatWallet(ctx, op.ID, "settle", 77000))
					}
					walletAssert(t, 77000, 77000, 1)
				}
			}
		})
	}
}

func TestDurableWalletCorrections(t *testing.T) {
	op := walletTestDB(t, ":memory:", true)
	ctx := t.Context()
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletAccepted, 704))
	task := &Midjourney{UserId: 701, ChannelId: 704, Quota: 100000, Status: "PENDING"}
	require.NoError(t, FinalizeSeatWalletTask(ctx, op.ID, 100000, &Log{ChannelId: 704, Quota: 100000}, task))
	for range 2 {
		handled, err := FinalizeMidjourneySeatWallet(ctx, task, true)
		require.NoError(t, err)
		require.True(t, handled)
	}
	walletAssert(t, 0, 100000, 1)
	var refunds int64
	require.NoError(t, DB.Model(&Log{}).Where("type = ?", LogTypeRefund).Count(&refunds).Error)
	require.EqualValues(t, 1, refunds)
	op.ID = strings.Repeat("f", 64)
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletReserved, 704))
	require.NoError(t, RefundSeatWallet(ctx, op.ID))
	for range 2 {
		require.NoError(t, AdjustSeatWallet(ctx, op.ID, "violation", "", 1000, Log{}))
	}
	walletAssert(t, 1000, 101000, 2)
	report, err := SeatWalletAudit(ctx)
	require.NoError(t, err)
	require.Equal(t, SeatWalletReport{Settled: 1, Refunded: 1, SettledQuota: 1000}, report)
}
