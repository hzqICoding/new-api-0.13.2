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
			require.False(t, db.Migrator().HasTable(&SeatAccessPolicy{}))
			require.ErrorIs(t, initializeSeatAccess(db, true), ErrWriterUnavailable)
			// Reproduce pre-144B DDL and ensure existing rows get zero, not NULL.
			require.NoError(t, db.Exec("ALTER TABLE seat_wallet_operations DROP COLUMN isolated_at").Error)
			require.False(t, SeatIsolationReady(db))
			require.NoError(t, db.Exec("ALTER TABLE admin_quota_reset_operations DROP COLUMN credit_binding").Error)
			require.NoError(t, db.Exec("INSERT INTO admin_quota_reset_operations(id,actor_id,target_id,applied) VALUES ('pre144',42,799,1)").Error)
			require.False(t, SeatCreditSchemaReady(db))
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
		require.True(t, SeatCreditSchemaReady(db))
		require.True(t, db.Migrator().HasTable(&SeatCycleWindowBalance{}))
		var untouched int64
		require.NoError(t, db.Raw("SELECT COUNT(*) FROM admin_quota_reset_operations WHERE id='pre144' AND applied=1 AND credit_binding=''").Scan(&untouched).Error)
		require.EqualValues(t, 1, untouched)
		var old int64
		require.NoError(t, db.Raw("SELECT COUNT(*) FROM seat_wallet_operations WHERE id='pre144' AND isolated_at=0").Scan(&old).Error)
		require.EqualValues(t, 1, old)
		require.NoError(t, db.AutoMigrate(&QuotaData{}))
		require.NoError(t, db.Create(&Channel{Id: 704, Name: "fixture", Status: 1}).Error)
		mysqlSeatRebase(t)
		mysqlCreditConflict(t)
		mysqlSeatAccessVersions(t)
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
	d := SeatUsageDecision{Disposition: CancelAwaitUsage, Digest: strings.Repeat("b", 64), Cancel: &CancelDecision{Source: "legacy_usage_499", Output: 69, StartedMS: time.Now().Add(-7 * time.Minute).UnixMilli(), FinishedMS: time.Now().Add(-6 * time.Minute).UnixMilli(), Budget: CancelBudget{Enabled: true, MaxTokens: 1500, HourCount: 12, DayCount: 40, HourTokens: 6000, DayTokens: 15000}}}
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
	for outcome, want := range map[string]int64{CancelAwaitUsage: 12, "frequency_limit": 88} {
		require.NoError(t, db.Model(&SeatCancelReceipt{}).Where("outcome = ?", outcome).Count(&n).Error)
		require.Equal(t, want, n)
	}
	require.NoError(t, db.Model(&SeatWalletEvent{}).Where("action = ?", CancelHoldReleased).Count(&n).Error)
	require.EqualValues(t, 100, n)
	var user User
	require.NoError(t, db.First(&user, 701).Error)
	require.Equal(t, 1000000, user.Quota)
	require.NoError(t, db.Model(&Log{}).Count(&n).Error)
	require.Zero(t, n)
	t.Logf("mysql=%s transactions=100 budget_lock_reads=%d unpriced=12 flagged=88 waived=0 balance=1000000 consume=0", version, locks.Load())
}

func mysqlSeatAccessVersions(t *testing.T) {
	t.Helper()
	t.Setenv("NEWAPI_SEAT_RESET_V2_ACTOR", "123")
	previous := seatAccessDB.Load()
	t.Cleanup(func() { seatAccessDB.Store(previous) })
	require.NoError(t, initializeSeatAccess(DB, true))
	ctx := t.Context()
	user := User{Id: 2701, Username: "access-fixture", AffCode: "access-fixture", Group: walletTestGroup,
		Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Quota: 98765, UsedQuota: 4321, RequestCount: 7}
	require.NoError(t, DB.Create(&user).Error)
	token := Token{Id: 2702, UserId: user.Id, Key: "accessfixturekey", Group: user.Group, Status: common.TokenStatusEnabled,
		RemainQuota: 22222, UsedQuota: 1234, ExpiredTime: time.Now().Add(time.Hour).Unix()}
	require.NoError(t, DB.Create(&token).Error)
	command := func(revision int64) SeatAccessInput {
		return SeatAccessInput{SeatID: 2088, Sequence: revision, ExpectedGroup: user.Group, Revision: revision,
			EffectiveUntil: token.ExpiredTime + revision, Enabled: revision%2 != 0}
	}
	read := func() SeatAccessInput {
		var row SeatAccessPolicy
		require.NoError(t, DB.First(&row, "user_id = ?", user.Id).Error)
		return row.SeatAccessInput
	}
	initial, err := PutSeatAccess(ctx, user.Id, 123, common.RoleAdminUser, command(1))
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, MigrateSeatResetV2(DB))
		require.NoError(t, initializeSeatAccess(DB, true))
		require.Equal(t, initial, read())
	}
	for _, round := range []struct {
		versions []int64
		max      int64
	}{
		{versions: []int64{19, 6, 24, 13, 21, 2, 24, 8, 23, 20}, max: 24},
		{versions: []int64{25, 36, 28, 22, 37, 35, 32, 26, 37, 34}, max: 37},
	} {
		start := make(chan struct{})
		type outcome struct {
			pending SeatAccessInput
			stored  SeatAccessInput
			err     error
		}
		results := make(chan outcome, len(round.versions))
		for _, revision := range round.versions {
			go func() {
				<-start
				pending := command(revision)
				stored, err := PutSeatAccess(ctx, user.Id, 123, common.RoleAdminUser, pending)
				results <- outcome{pending: pending, stored: stored, err: err}
			}()
		}
		close(start)
		max := command(round.max)
		for range round.versions {
			result := <-results
			if result.err == nil {
				require.Equal(t, result.pending, result.stored)
			} else {
				require.Less(t, result.pending.Revision, max.Revision)
				require.ErrorIs(t, result.err, ErrAdminResourceConflict)
			}
		}
		require.Equal(t, max, read())
		_, err := ReadRelayUser(ctx, user.Id)
		if max.Enabled {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, ErrSeatAccessInactive)
		}
	}
	// A genuine return to an earlier seat must not be undone by a late
	// acknowledgement from the newer numbered seat.
	rejoin := command(39)
	rejoin.SeatID = 2087
	rejoin.Revision = 2
	_, err = PutSeatAccess(ctx, user.Id, 123, common.RoleAdminUser, rejoin)
	require.NoError(t, err)
	require.Equal(t, rejoin, read())
	_, err = PutSeatAccess(ctx, user.Id, 123, common.RoleAdminUser, command(37))
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	require.Equal(t, rejoin, read())
	t.Log("earlier seat rebound with higher sequence; older delivery rejected")
	_, err = PutSeatAccess(ctx, user.Id, 123, common.RoleAdminUser, command(24))
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	var stored User
	require.NoError(t, DB.First(&stored, user.Id).Error)
	require.Equal(t, []int{user.Quota, user.UsedQuota, user.RequestCount, user.Status}, []int{stored.Quota, stored.UsedQuota, stored.RequestCount, stored.Status})
	var key Token
	require.NoError(t, DB.First(&key, token.Id).Error)
	require.Equal(t, []int{token.RemainQuota, token.UsedQuota, token.Status}, []int{key.RemainQuota, key.UsedQuota, key.Status})
	require.Equal(t, token.ExpiredTime, key.ExpiredTime)
	var rows int64
	require.NoError(t, DB.Model(&SeatWalletOperation{}).Where("user_id = ?", user.Id).Count(&rows).Error)
	require.Zero(t, rows)
	require.NoError(t, DB.Model(&Log{}).Where("user_id = ?", user.Id).Count(&rows).Error)
	require.Zero(t, rows)
	t.Log("seat access DDL replayed twice with prior record intact; 20 concurrent updates ended at pause 24 and renewal 37; user, key funds and consumption records unchanged")
}

// Apply and cancel race with the same durable ID. A writer which wins
// at the row lock decides the result for all future retries.
func mysqlCreditConflict(t *testing.T) {
	t.Helper()
	now := time.Now().Unix()
	generation, err := SeatCreditGeneration(t.Context(), 701)
	require.NoError(t, err)
	for i := range 10 {
		in := SeatCreditInput{Generation: generation, OperationID: fmt.Sprintf("%032x", i+5000), ExpectedGroup: walletTestGroup, DeltaQuota: 1000, WindowSeconds: 604800, WindowQuota: 1000, ValidUntil: now + 3600}
		// Force both valid terminal orders at least once. The other eight
		// IDs race without ordering the two types of request.
		if i < 2 {
			r, e := ApplySeatCredit(t.Context(), 701, 123, common.RoleAdminUser, in, i == 1)
			require.NoError(t, e)
			require.Equal(t, i == 0, r.Applied)
		}
		start := make(chan struct{})
		errCh := make(chan error, 10)
		for j := range 10 {
			go func() {
				<-start
				_, e := ApplySeatCredit(t.Context(), 701, 123, common.RoleAdminUser, in, j%2 == 0)
				errCh <- e
			}()
		}
		close(start)
		var first error
		for range 10 {
			if err := <-errCh; err != nil && first == nil {
				first = err
			}
		}
		require.NoError(t, first)
		r, err := ApplySeatCredit(t.Context(), 701, 123, common.RoleAdminUser, in, false)
		require.NoError(t, err)
		require.NotEqual(t, r.Applied, r.Cancelled)
		mismatch := in
		mismatch.WindowSeconds = 18000
		_, err = ApplySeatCredit(t.Context(), 701, 123, common.RoleAdminUser, mismatch, false)
		require.ErrorIs(t, err, ErrAdminResourceConflict)
	}
	var n, granted int64
	require.NoError(t, DB.Raw("SELECT COUNT(*),SUM(applied) FROM admin_quota_reset_operations WHERE expires_at=-2 AND credit_binding<>'' AND applied<>cancelled").Row().Scan(&n, &granted))
	require.EqualValues(t, 10, n)
	require.Positive(t, granted)
	require.Less(t, granted, int64(10))
	balance146(t, 250000000+1000*granted)
	t.Logf("100 concurrent credit/cancel attempts across 10 operation IDs: applied=%d cancelled=%d", granted, n-granted)
}
