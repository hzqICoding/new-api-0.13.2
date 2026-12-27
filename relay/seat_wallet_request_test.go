package relay

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type walletTransportFixture struct {
	channel.Adaptor
	attempts int
	status   int
}

func (a *walletTransportFixture) DoRequest(_ *gin.Context, _ *relaycommon.RelayInfo, _ io.Reader) (any, error) {
	a.attempts++
	if a.status == 0 {
		return nil, errors.New("synthetic transport loss")
	}
	return &http.Response{StatusCode: a.status, Body: http.NoBody}, nil
}

func TestDurableWalletAdaptorBoundary(t *testing.T) {
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "true")
	t.Setenv("LOG_SQL_DSN", "")
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	redis := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() { common.RedisEnabled = redis })
	prior, logs, batch := model.DB, model.LOG_DB, common.BatchUpdateEnabled
	model.DB, model.LOG_DB, common.BatchUpdateEnabled = db, db, true
	t.Cleanup(func() { model.DB, model.LOG_DB, common.BatchUpdateEnabled = prior, logs, batch; _ = pool.Close() })
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Log{}, &model.QuotaData{}, &model.SeatTransferOperation{}))
	require.NoError(t, model.MigrateSeatWallet(db))
	const group = "cptm-test"
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "local", Group: group, Quota: 1000000, Status: common.UserStatusEnabled}).Error)
	require.NoError(t, db.Create(&model.Token{Id: 2, UserId: 1, Key: "fixture", Group: group, UnlimitedQuota: true, Status: common.TokenStatusEnabled}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: 3, Status: 1}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: 4, Status: 1}).Error)
	prepare := func(id string) (*gin.Context, *relaycommon.RelayInfo, *types.NewAPIError) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("synthetic"))
		c.Request.Header.Set("Idempotency-Key", id)
		t.Cleanup(func() { common.CleanupBodyStorage(c) })
		info := &relaycommon.RelayInfo{UserId: 1, TokenId: 2, TokenUnlimited: true, UserGroup: group, UsingGroup: group, TokenGroup: group,
			ForcePreConsume: true, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 3}, OriginModelName: "fixture"}
		info.UserSetting.BillingPreference = "wallet_only"
		info.PriceData.GroupRatioInfo.CarpoolPricedAt = 1
		return c, info, service.PreConsumeBilling(c, 100000, info)
	}
	c, info, apiErr := prepare("same-external-operation")
	require.Nil(t, apiErr)
	a := &walletTransportFixture{status: 429}
	_, err = requestWithWallet(a, c, info, nil)
	require.NoError(t, err)
	require.False(t, service.WalletRetryUnsafe(info))
	a.status = 200
	info.ChannelId = 4
	_, err = requestWithWallet(a, c, info, nil)
	require.NoError(t, err)
	require.True(t, service.WalletRetryUnsafe(info))
	_, err = requestWithWallet(a, c, info, nil)
	require.Error(t, err)
	require.Equal(t, 2, a.attempts)
	require.NoError(t, info.Billing.Settle(80000))
	service.FinishSeatWallet(c, info)
	_, _, apiErr = prepare("same-external-operation")
	require.NotNil(t, apiErr)
	require.Equal(t, 409, apiErr.StatusCode)
	require.Equal(t, 2, a.attempts)
	c, info, apiErr = prepare("another-operation")
	require.Nil(t, apiErr)
	a.status = 0
	_, err = requestWithWallet(a, c, info, nil)
	require.Error(t, err)
	require.True(t, service.WalletRetryUnsafe(info))
	service.FinishSeatWallet(c, info)
	report, err := model.SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.Equal(t, model.SeatWalletReport{Settled: 1, SettledQuota: 80000, Unknown: 1, ReservedQuota: 100000}, report)
	var ch model.Channel
	require.NoError(t, db.First(&ch, 4).Error)
	require.EqualValues(t, 80000, ch.UsedQuota)
}
