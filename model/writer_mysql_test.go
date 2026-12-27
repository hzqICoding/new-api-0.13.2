package model

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/writerlease"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestWalletMySQLIsolated(t *testing.T) {
	if os.Getenv("PHASE106_ISOLATED_MYSQL") != "1" {
		t.Skip("disposable mysql fixture only")
	}
	name, _ := os.Hostname()
	if name != "arm-106-lab" {
		t.Fatal("expected lab UTS")
	}
	// Only a fresh local schema on the isolated runner may be used.
	const dsn = "root@tcp(127.0.0.1:13316)/wallet_fixture?parseTime=true&timeout=3s"
	t.Setenv("LOG_SQL_DSN", "")
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "true")
	oldBatch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	defer func() { common.BatchUpdateEnabled = oldBatch }()
	root, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	ctl, err := root.DB()
	require.NoError(t, err)
	defer ctl.Close()
	var tables int64
	require.NoError(t, root.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()").Scan(&tables).Error)
	require.Zero(t, tables)
	require.NoError(t, root.Exec("CREATE TABLE carpool_writer_leases(service VARCHAR(32) PRIMARY KEY,holder VARCHAR(64),lease_epoch BIGINT,expires_ms BIGINT,renewals BIGINT,enabled TINYINT,boot_id CHAR(32) NOT NULL) ENGINE=InnoDB").Error)
	require.NoError(t, root.Exec("INSERT INTO carpool_writer_leases VALUES('new-api','lab',5,9000000000000,0,1,'')").Error)
	require.NoError(t, root.AutoMigrate(&User{}, &Token{}, &Channel{}, &Log{}, &SeatTransferOperation{}, &Task{}, &Midjourney{}, &QuotaData{}, &AdminQuotaResetOperation{}))
	require.NoError(t, MigrateSeatWallet(root))
	require.NoError(t, root.Create(&User{Id: 701, Group: walletTestGroup, Username: "test", Status: common.UserStatusEnabled, Quota: 1000000}).Error)
	require.NoError(t, root.Create(&Token{Id: 702, Key: "fixture-106-only", UserId: 701, Group: walletTestGroup, Status: common.TokenStatusEnabled, RemainQuota: 300000, UnlimitedQuota: true}).Error)
	require.NoError(t, root.Create(&Channel{Id: 704, Name: "fixture", Status: 1}).Error)
	db, err := openWriterDB(dsn, writerlease.Config{Service: "new-api", Holder: "lab", Epoch: 5})
	require.NoError(t, err)
	old, oldLog := DB, LOG_DB
	DB, LOG_DB = db, db
	defer func() { _ = CloseDB(); DB, LOG_DB = old, oldLog; currentWriter.Store(nil) }()
	ctx := context.Background()
	op := SeatWalletOperation{ID: strings.Repeat("a", 64), Fingerprint: strings.Repeat("b", 64), UserID: 701, TokenID: 702, SeatGroup: walletTestGroup, ModelName: "synthetic", RequestID: "mysql-id", ReservedQuota: 100000}
	var wg sync.WaitGroup
	responses := make(chan error, 12)
	for range 12 {
		wg.Add(1)
		go func() { defer wg.Done(); responses <- BeginSeatWallet(ctx, op) }()
	}
	wg.Wait()
	close(responses)
	grants := 0
	for e := range responses {
		if e == nil {
			grants++
		} else {
			require.ErrorIs(t, e, ErrWalletReplay)
		}
	}
	require.Equal(t, 1, grants)
	require.NoError(t, ResizeSeatWallet(ctx, op.ID, 100000, 125000))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletAccepted, 704))
	for range 3 {
		require.NoError(t, FinalizeSeatWallet(ctx, op.ID, 80000, &Log{Quota: 80000, ChannelId: 704, Other: "{}"}))
	}
	walletAssert(t, 80000, 80000, 1)
	report, e := SeatWalletAudit(ctx)
	require.NoError(t, e)
	require.Zero(t, report.LogMismatch)
	require.EqualValues(t, 1, report.Settled)
	// Control mutations may not use pending reservations as headroom.
	other := op
	other.ID = strings.Repeat("d", 64)
	other.RequestID = "mysql-reserved"
	require.NoError(t, BeginSeatWallet(ctx, other))
	reset := AdminQuotaResetInput{OperationID: "mysql-reset", ActorID: 9, ActorRole: common.RoleAdminUser,
		TargetID: 701, DeltaQuota: 100000, CeilingQuota: 920000, ExpectedGroup: walletTestGroup, ExpiresAt: time.Now().Unix() + 300}
	_, e = ApplyAdminQuotaReset(reset)
	require.ErrorIs(t, e, ErrAdminResourceConflict)
	require.ErrorIs(t, AdminAdjustUserQuota(701, 200000), ErrAdminResourceConflict)
	require.NoError(t, ResolveSeatWallet(ctx, other.ID, "unknown", 0))
	_, e = ApplyAdminQuotaReset(reset)
	require.ErrorIs(t, e, ErrAdminResourceConflict)
	require.NoError(t, ResolveSeatWallet(ctx, other.ID, "refund", 0))
	result, e := ApplyAdminQuotaReset(reset)
	require.NoError(t, e)
	require.EqualValues(t, 920000, result.Quota)
	result, e = ApplyAdminQuotaReset(reset)
	require.NoError(t, e)
	require.EqualValues(t, 920000, result.Quota)
	// Check a database-level revocation between reservation and dispatch.
	other.ID = strings.Repeat("e", 64)
	other.RequestID = "mysql-revoked"
	require.NoError(t, BeginSeatWallet(ctx, other))
	require.NoError(t, root.Delete(&Token{}, 702).Error)
	require.Error(t, MarkSeatWallet(ctx, other.ID, WalletDispatching, 704))
	require.NoError(t, RefundSeatWallet(ctx, other.ID))
	var revoked Token
	require.NoError(t, root.Unscoped().First(&revoked, 702).Error)
	require.True(t, revoked.DeletedAt.Valid)
	require.EqualValues(t, 80000, revoked.UsedQuota)
	// Verify a stale generation with a fresh, otherwise eligible credential.
	require.NoError(t, root.Create(&Token{Id: 703, Key: "fresh-credential-fixture", UserId: 701, Group: walletTestGroup, Status: common.TokenStatusEnabled, RemainQuota: 300000, UnlimitedQuota: true}).Error)
	op.TokenID = 703
	op.ID = strings.Repeat("f", 64)
	op.RequestID = "mysql-fresh"
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.NoError(t, RefundSeatWallet(ctx, op.ID))
	report, e = SeatWalletAudit(ctx)
	require.NoError(t, e)
	require.Equal(t, SeatWalletReport{Settled: 1, Refunded: 3, SettledQuota: 80000}, report)
	require.NoError(t, root.Exec("UPDATE carpool_writer_leases SET lease_epoch=6").Error)
	op.ID = strings.Repeat("c", 64)
	if BeginSeatWallet(ctx, op) == nil {
		t.Fatal("stale generation allowed")
	}
	var left int64
	require.NoError(t, root.Raw("SELECT quota FROM users WHERE id=701").Scan(&left).Error)
	require.EqualValues(t, 920000, left)
}
