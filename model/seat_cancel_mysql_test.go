package model

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	driver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Never consume a service DSN. The runner creates a unique, unprivileged
// local schema and a nonce table before handing the fixture to the test.
func TestCancel499MySQL84(t *testing.T) {
	phase := os.Getenv("FIXTURE142_PHASE")
	if phase == "" {
		t.Skip("local disposable mysql 8.4 only")
	}
	dsn := os.Getenv("FIXTURE142_DSN")
	cfg, err := driver.ParseDSN(dsn)
	require.NoError(t, err)
	host, _, err := net.SplitHostPort(cfg.Addr)
	require.NoError(t, err)
	require.True(t, cfg.Net == "tcp" && host == "127.0.0.1" && cfg.User == "fixture142" && strings.HasPrefix(cfg.DBName, "isolated142_") && !cfg.MultiStatements)
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	pool.SetMaxOpenConns(120)
	pool.SetMaxIdleConns(106)
	var stamp, version string
	require.NoError(t, db.Raw("SELECT stamp FROM fixture_marker").Scan(&stamp).Error)
	require.True(t, len(stamp) == 32 && stamp == os.Getenv("FIXTURE142_NONCE"))
	require.NoError(t, db.Raw("SELECT version()").Scan(&version).Error)
	require.True(t, strings.HasPrefix(version, "8.4."))
	oldMYSQL := common.UsingMySQL
	common.UsingMySQL = true
	initCol()
	defer func() { common.UsingMySQL = oldMYSQL; initCol() }()
	if phase == "schema" {
		require.False(t, db.Migrator().HasTable(&SeatCancelReceipt{}))
		require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &Channel{}, &Log{}, &SeatTransferOperation{}, &AdminQuotaResetOperation{}, &SeatResetIntent{}, &SeatUsageAttempt{}))
		require.NoError(t, MigrateSeatWallet(db))
		if os.Getenv("FIXTURE144B") == "true" {
			// Reproduce pre-144B DDL and ensure existing rows get zero, not NULL.
			require.NoError(t, db.Exec("ALTER TABLE seat_wallet_operations DROP COLUMN isolated_at").Error)
			require.False(t, SeatIsolationReady(db))
			require.NoError(t, db.Exec("INSERT INTO seat_wallet_operations(id,fingerprint,user_id,state) VALUES ('pre144','test',799,'refunded')").Error)
		}
		return
	}
	require.Equal(t, "verify", phase)
	for idx, want := range map[string]string{"PRIMARY": "operation_id", "idx_cancel_budget": "user_id,created_at"} {
		var got string
		require.NoError(t, db.Raw("SELECT GROUP_CONCAT(column_name ORDER BY seq_in_index) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='seat_cancel_receipts' AND index_name=?", idx).Scan(&got).Error)
		require.Equal(t, want, got)
	}
	require.NoError(t, db.Exec("CREATE TABLE fixture_epoch (epoch BIGINT PRIMARY KEY) ENGINE=InnoDB").Error)
	require.NoError(t, db.Exec("INSERT INTO fixture_epoch VALUES (2)").Error)
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "true")
	oldDB, oldLog, redis, batch := DB, LOG_DB, common.RedisEnabled, common.BatchUpdateEnabled
	DB, LOG_DB, common.RedisEnabled, common.BatchUpdateEnabled = db, db, false, false
	fence := currentWriter.Swap(&writerFence{epoch: 2, valid: func() bool { return true }, check: func(ctx context.Context, c gorm.ConnPool) error {
		var n int
		return c.QueryRowContext(ctx, "SELECT epoch FROM fixture_epoch WHERE epoch=2 FOR SHARE").Scan(&n)
	}})
	defer func() {
		DB, LOG_DB, common.RedisEnabled, common.BatchUpdateEnabled = oldDB, oldLog, redis, batch
		currentWriter.Store(fence)
	}()
	require.NoError(t, db.Create(&User{Id: 701, Group: walletTestGroup, Username: "synthetic", Status: common.UserStatusEnabled, Quota: 1000000}).Error)
	require.NoError(t, db.Create(&Token{Id: 702, UserId: 701, Group: walletTestGroup, Key: "fixture-only", Status: common.TokenStatusEnabled, UnlimitedQuota: true, RemainQuota: 300000}).Error)
	if os.Getenv("FIXTURE144B") == "true" {
		require.True(t, SeatIsolationReady(db))
		var old int64
		require.NoError(t, db.Raw("SELECT COUNT(*) FROM seat_wallet_operations WHERE id='pre144' AND isolated_at=0").Scan(&old).Error)
		require.EqualValues(t, 1, old)
		require.NoError(t, db.AutoMigrate(&QuotaData{}))
		require.NoError(t, db.Create(&Channel{Id: 704, Name: "fixture", Status: 1}).Error)
		mysqlSeatRebase(t)
		return
	}
	if os.Getenv("FIXTURE146_ROLLOVER") == "true" {
		require.NoError(t, db.AutoMigrate(&QuotaData{}))
		require.NoError(t, db.Create(&Channel{Id: 704, Name: "fixture", Status: 1}).Error)
		in := SeatResetRequest{OperationID: strings.Repeat("a", 32), ExpectedGroup: walletTestGroup, ActorID: 123, ActorRole: common.RoleAdminUser, TargetID: 701, BusinessKey: strings.Repeat("c", 64), Binding: strings.Repeat("d", 64), ExpiresAt: time.Now().Unix() + 900}
		concurrentCycle146(t, setup146(t, in), SeatWalletOperation{Fingerprint: strings.Repeat("b", 64), UserID: 701, TokenID: 702, SeatGroup: walletTestGroup, ModelName: "synthetic", ReservedQuota: 100000})
		return
	}
	ctx := t.Context()
	for i := 1; i <= 100; i++ {
		op := SeatWalletOperation{ID: fmt.Sprintf("%064x", i), RequestID: fmt.Sprintf("test-%d", i), UserID: 701, TokenID: 702, ModelName: "synthetic", SeatGroup: walletTestGroup, Fingerprint: strings.Repeat("f", 64), ReservedQuota: 100}
		require.NoError(t, BeginSeatWallet(ctx, op))
		require.NoError(t, DispatchSeatWallet(ctx, op.ID, 704, ""))
		a := SeatUsageAttempt{ID: fmt.Sprintf("%032x", i), OperationID: op.ID, RequestID: op.RequestID, UserID: 701, TokenID: 702, ChannelID: 704, APIKeyID: 1, Protocol: "responses", SeatGroup: walletTestGroup, Binding: strings.Repeat("a", 64), ModelName: op.ModelName, UpstreamModel: op.ModelName, Price: `{"Version":1,"Automatic":true,"ImageDeclared":true,"WebSearch":{"Price":10}}`}
		require.NoError(t, RegisterSeatUsageAttempt(ctx, a))
		require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletUnknown, 704))
	}
	rows, err := DueSeatUsage(ctx, 701)
	require.NoError(t, err)
	require.Len(t, rows, 100)
	var locks atomic.Int64
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("fixture:count_for_update", func(tx *gorm.DB) {
		if tx.Statement.Table == "seat_cancel_receipts" && strings.Contains(tx.Statement.SQL.String(), "FOR UPDATE") {
			locks.Add(1)
		}
	}))
	d := SeatUsageDecision{Disposition: WalletRefunded, Digest: strings.Repeat("b", 64), Cancel: &CancelDecision{Source: "legacy_usage_499", Output: 69, StartedMS: time.Now().Add(-7 * time.Minute).UnixMilli(), FinishedMS: time.Now().Add(-6 * time.Minute).UnixMilli(), Budget: CancelBudget{Enabled: true, MaxTokens: 1500, HourCount: 12, DayCount: 40, HourTokens: 6000, DayTokens: 15000}}}
	// Guarantee simultaneous open transactions before the locking user read.
	var ready sync.WaitGroup
	ready.Add(100)
	goNow := make(chan struct{})
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fixture:barrier", func(tx *gorm.DB) {
		if tx.Statement.Table == "seat_wallet_operations" && len(tx.Statement.Selects) == 1 && tx.Statement.Selects[0] == "user_id" {
			ready.Done()
			select {
			case <-goNow:
			case <-ctx.Done():
			}
		}
	}))
	errorsCh := make(chan error, 100)
	for _, row := range rows {
		go func() { errorsCh <- CommitSeatUsage(ctx, row, d, true) }()
	}
	all := make(chan struct{})
	go func() { ready.Wait(); close(all) }()
	select {
	case <-all:
		close(goNow)
	case <-time.After(6 * time.Second):
		close(goNow)
		t.Fatal("transaction barrier not reached")
	}
	for range rows {
		require.NoError(t, <-errorsCh)
	}
	require.EqualValues(t, 100, locks.Load())
	var n int64
	for outcome, want := range map[string]int64{CancelWaived: 12, "frequency_limit": 88} {
		require.NoError(t, db.Model(&SeatCancelReceipt{}).Where("outcome = ?", outcome).Count(&n).Error)
		require.Equal(t, want, n)
	}
	require.NoError(t, db.Model(&SeatWalletEvent{}).Where("action = ?", CancelWaived).Count(&n).Error)
	require.EqualValues(t, 12, n)
	var user User
	require.NoError(t, db.First(&user, 701).Error)
	require.Equal(t, 991200, user.Quota)
	require.NoError(t, db.Model(&Log{}).Count(&n).Error)
	require.Zero(t, n)
	t.Logf("mysql=%s transactions=100 budget_lock_reads=%d waived=12 blocked=88 balance=991200 consume=0", version, locks.Load())
}
