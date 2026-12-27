package middleware

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	relayFixtureUser  = 8061
	relayFixtureToken = 8062
	relayFixtureKey   = "jointadmissionfixture"
	relayFixtureGroup = "carpool-admission-fixture"
	relayFixturePath  = "/v1/responses"
)

func jointAdmissionFixture(t *testing.T, waitSeconds int) (*gorm.DB, *carpoolLimiter, *admission.Scheduler) {
	t.Helper()
	require.NoError(t, i18n.Init())
	t.Setenv("SQL_DSN", "local")
	oldDB, oldPath, oldMaster, oldSQLite := model.DB, common.SQLitePath, common.IsMasterNode, common.UsingSQLite
	oldRedis, oldBatch := common.RedisEnabled, common.BatchUpdateEnabled
	common.SQLitePath, common.IsMasterNode = filepath.Join(t.TempDir(), "joint.db"), false
	common.RedisEnabled, common.BatchUpdateEnabled = false, false
	t.Cleanup(func() {
		model.DB, common.SQLitePath, common.IsMasterNode, common.UsingSQLite = oldDB, oldPath, oldMaster, oldSQLite
		common.RedisEnabled, common.BatchUpdateEnabled = oldRedis, oldBatch
	})
	require.NoError(t, model.InitDB())
	db := model.DB
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.SeatTransferOperation{}))
	require.NoError(t, db.Create(&model.User{
		Id: relayFixtureUser, Username: "joint-fixture", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: relayFixtureGroup, AffCode: "joint-fixture", Quota: 0,
	}).Error)
	require.NoError(t, db.Create(&model.Token{
		Id: relayFixtureToken, UserId: relayFixtureUser, Key: relayFixtureKey, Name: "fixture",
		Status: common.TokenStatusEnabled, Group: relayFixtureGroup, UnlimitedQuota: true, ExpiredTime: -1,
	}).Error)
	groups := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(groups)) })
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"carpool-admission-fixture":1}`))
	l := newCarpoolLimiter()
	now := time.Now()
	raw := fmt.Sprintf(`{"version":1,"mode":"enforce","issued_at":%q,"expires_at":%q,"wait_seconds":%d,"user_limits":{%q:1}}`,
		now.Format(time.RFC3339Nano), now.Add(time.Minute).Format(time.RFC3339Nano), waitSeconds, "8061")
	l.readPolicy = func() string { return raw }
	s := admission.New()
	require.NoError(t, s.Configure(admission.Config{Mode: admission.Enforce, ThresholdMiB: 16, Wait: 4 * time.Second}))
	return db, l, s
}

func jointAdmissionRouter(l *carpoolLimiter, s *admission.Scheduler, end gin.HandlerFunc) *gin.Engine {
	r := gin.New()
	r.Use(DecompressRequestMiddleware(), BodyStorageCleanup())
	r.POST(relayFixturePath, RelayTokenAuth(), func(c *gin.Context) {
		pending, ok := c.Get(pendingRelayIdentityKey)
		if !ok {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		l.jointRelayAdmission(c, s, pending.(*relayIdentity), true)
	}, end)
	return r
}

type relayAdmissionBody struct{ reads atomic.Int32 }

func (b *relayAdmissionBody) Read([]byte) (int, error) {
	b.reads.Add(1)
	return 0, io.EOF
}

func jointAdmissionRequest(ctx context.Context) (*http.Request, *relayAdmissionBody) {
	body := &relayAdmissionBody{}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, relayFixturePath, body)
	req.Header.Set("Authorization", "Bearer sk-"+relayFixtureKey)
	req.ContentLength = 20 * admission.MiB
	return req, body
}

func waitForJointSeatQueue(t *testing.T, limiter *carpoolLimiter) {
	t.Helper()
	require.Eventually(t, func() bool {
		limiter.mu.Lock()
		defer limiter.mu.Unlock()
		user := limiter.users[relayFixtureUser]
		return user != nil && len(user.waiters) == 1
	}, time.Second, 5*time.Millisecond)
}

func assertNoJointBodyReservation(t *testing.T, scheduler *admission.Scheduler) {
	t.Helper()
	stats := scheduler.Snapshot().Live
	require.Zero(t, stats.TotalBytes)
	require.Zero(t, stats.Parsing)
	require.Zero(t, stats.Queued)
}

func TestJointRelayDoesNotHoldTicketOrSeatProtectionWhileWaiting(t *testing.T) {
	_, l, s := jointAdmissionFixture(t, 3)
	hold := l.acquire(context.Background(), relayFixtureUser, relayFixturePath)
	require.NotZero(t, hold.lease.id)
	t.Cleanup(func() { l.release(hold.lease) })
	committed := make(chan bool, 1)
	finish := make(chan struct{})
	r := jointAdmissionRouter(l, s, func(c *gin.Context) {
		var buffer [1]byte
		_, _ = c.Request.Body.Read(buffer[:])
		committed <- admission.FromContext(c.Request.Context()) != nil && c.GetInt("token_id") == relayFixtureToken
		<-finish
		c.Status(http.StatusNoContent)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, body := jointAdmissionRequest(ctx)
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { r.ServeHTTP(response, request); close(done) }()
	finished := false
	defer func() {
		if !finished {
			close(finish)
		}
		<-done
	}()
	waitForJointSeatQueue(t, l)
	assertNoJointBodyReservation(t, s)
	require.Zero(t, body.reads.Load())
	onlySeat := model.BeginSeatRelay(relayFixtureUser)
	require.NotNil(t, onlySeat)
	exclusive := model.TryExclusiveSeatRelay(relayFixtureUser)
	onlySeat()
	require.True(t, exclusive, "queued request occupied the seat transfer count")
	l.release(hold.lease)
	select {
	case ok := <-committed:
		require.True(t, ok)
	case <-time.After(2 * time.Second):
		t.Fatal("request did not receive joint admission")
	}
	require.EqualValues(t, 20*admission.MiB, s.Snapshot().Live.TotalBytes)
	require.EqualValues(t, 1, body.reads.Load())
	close(finish)
	finished = true
	<-done
	require.Equal(t, http.StatusNoContent, response.Code)
	assertNoJointBodyReservation(t, s)
}

func TestJointRelayRevalidatesQueuedIdentityAndCleansTemporaryTickets(t *testing.T) {
	for _, test := range []struct {
		name   string
		code   int
		change func(*gorm.DB, context.CancelFunc) error
	}{
		{"revoked", 401, func(db *gorm.DB, _ context.CancelFunc) error {
			return db.Model(&model.Token{}).Where("id = ?", relayFixtureToken).Update("status", common.TokenStatusDisabled).Error
		}},
		{"expired", 401, func(db *gorm.DB, _ context.CancelFunc) error {
			return db.Model(&model.Token{}).Where("id = ?", relayFixtureToken).Update("expired_time", time.Now().Unix()-5).Error
		}},
		{"new segment", 503, func(db *gorm.DB, _ context.CancelFunc) error {
			return db.Model(&model.Token{}).Where("id = ?", relayFixtureToken).Update("id", relayFixtureToken+1).Error
		}},
		{"reassigned owner", 503, func(db *gorm.DB, _ context.CancelFunc) error {
			if err := db.Create(&model.User{Id: relayFixtureUser + 1, Username: "joint-fixture-other",
				Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: relayFixtureGroup, AffCode: "joint-fixture-other"}).Error; err != nil {
				return err
			}
			return db.Model(&model.Token{}).Where("id = ?", relayFixtureToken).Update("user_id", relayFixtureUser+1).Error
		}},
		{"IP permission changed", 403, func(db *gorm.DB, _ context.CancelFunc) error {
			return db.Model(&model.Token{}).Where("id = ?", relayFixtureToken).Update("allow_ips", "198.51.100.0/24").Error
		}},
		{"transfer preparing", 503, func(db *gorm.DB, _ context.CancelFunc) error {
			return db.Model(&model.Token{}).Where("id = ?", relayFixtureToken).Update("status", model.TokenStatusSeatTransfer).Error
		}},
		{"durable transfer pending", 503, func(db *gorm.DB, _ context.CancelFunc) error {
			return db.Create(&model.SeatTransferOperation{ID: "fixture", UserID: relayFixtureUser, State: "prepared"}).Error
		}},
		{"cancelled", 200, func(_ *gorm.DB, cancel context.CancelFunc) error { cancel(); return nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, l, s := jointAdmissionFixture(t, 3)
			hold := l.acquire(context.Background(), relayFixtureUser, relayFixturePath)
			t.Cleanup(func() { l.release(hold.lease) })
			var reached atomic.Bool
			r := jointAdmissionRouter(l, s, func(*gin.Context) { reached.Store(true) })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			request, body := jointAdmissionRequest(ctx)
			response := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { r.ServeHTTP(response, request); close(done) }()
			defer func() { cancel(); <-done }()
			waitForJointSeatQueue(t, l)
			assertNoJointBodyReservation(t, s)
			require.NoError(t, test.change(db, cancel))
			l.release(hold.lease)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("failed admission did not finish")
			}
			require.Equal(t, test.code, response.Code)
			require.False(t, reached.Load())
			require.Zero(t, body.reads.Load())
			assertNoJointBodyReservation(t, s)
			require.NotContains(t, response.Body.String(), relayFixtureKey)
			if test.name == "expired" {
				var token model.Token
				require.NoError(t, db.First(&token, relayFixtureToken).Error)
				require.Equal(t, common.TokenStatusEnabled, token.Status, "read-only authentication persisted a status change")
			}
		})
	}
}

func TestJointRelayKeepsSeatTimeoutAndFreePricingBoundary(t *testing.T) {
	_, l, s := jointAdmissionFixture(t, 1)
	hold := l.acquire(context.Background(), relayFixtureUser, relayFixturePath)
	t.Cleanup(func() { l.release(hold.lease) })
	var reached atomic.Bool
	r := jointAdmissionRouter(l, s, func(c *gin.Context) {
		reached.Store(true)
		c.Status(http.StatusNoContent)
	})
	request, body := jointAdmissionRequest(context.Background())
	response := httptest.NewRecorder()
	start := time.Now()
	r.ServeHTTP(response, request)
	require.Equal(t, http.StatusTooManyRequests, response.Code)
	require.Less(t, time.Since(start), 3*time.Second, "cached body timeout extended the shorter seat budget")
	require.Zero(t, body.reads.Load())
	require.False(t, reached.Load())
	assertNoJointBodyReservation(t, s)

	l.release(hold.lease)
	common.OptionMapRWMutex.Lock()
	oldOptions := common.OptionMap
	common.OptionMap = map[string]string{billing_setting.CarpoolBillingPolicyKey: fmt.Sprintf(
		`{"version":1,"issued_at":%q,"groups":[%q],"model_multipliers":{}}`,
		time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"), relayFixtureGroup)}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		common.OptionMap = oldOptions
		common.OptionMapRWMutex.Unlock()
	})
	_, _, managed := billing_setting.ResolveCarpoolBilling(relayFixtureGroup, "")
	require.True(t, managed, "wallet branch must be active")
	request, _ = jointAdmissionRequest(context.Background())
	response = httptest.NewRecorder()
	r.ServeHTTP(response, request)
	require.Equal(t, http.StatusNoContent, response.Code, "zero wallet must reach the actual pricing decision for a possible free model")
	require.True(t, reached.Load())
	assertNoJointBodyReservation(t, s)
}

func TestJointRelayBodyQueueNeverTakesSeatAndDeniedAuthNeverQueues(t *testing.T) {
	_, l, s := jointAdmissionFixture(t, 3)
	first, err := s.Acquire(context.Background(), relayFixtureUser+10, 40*admission.MiB, time.Time{})
	require.NoError(t, err)
	defer first.Close()
	second, err := s.Acquire(context.Background(), relayFixtureUser+11, 24*admission.MiB, time.Time{})
	require.NoError(t, err)
	defer second.Close()
	r := jointAdmissionRouter(l, s, func(c *gin.Context) { c.Status(http.StatusNoContent) })
	request, body := jointAdmissionRequest(context.Background())
	request.Header.Set("Authorization", "Bearer sk-notvalid")
	response := httptest.NewRecorder()
	r.ServeHTTP(response, request)
	require.Equal(t, http.StatusUnauthorized, response.Code)
	require.Zero(t, body.reads.Load())
	require.Zero(t, s.Snapshot().Live.Queued)

	ctx, cancel := context.WithCancel(context.Background())
	request, body = jointAdmissionRequest(ctx)
	response = httptest.NewRecorder()
	done := make(chan struct{})
	go func() { r.ServeHTTP(response, request); close(done) }()
	defer func() { cancel(); <-done }()
	require.Eventually(t, func() bool { return s.Snapshot().Live.Queued == 1 }, time.Second, 5*time.Millisecond)
	require.Zero(t, body.reads.Load())
	l.mu.Lock()
	seatWaiting := l.users[relayFixtureUser] != nil
	l.mu.Unlock()
	require.False(t, seatWaiting)
	onlySeat := model.BeginSeatRelay(relayFixtureUser)
	require.NotNil(t, onlySeat)
	exclusive := model.TryExclusiveSeatRelay(relayFixtureUser)
	onlySeat()
	require.True(t, exclusive)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled body queue did not release")
	}
	require.Zero(t, s.Snapshot().Live.Queued)
	require.EqualValues(t, 64*admission.MiB, s.Snapshot().Live.TotalBytes)
}

func TestJointRelayKeepsExistingExclusiveSeatProtection(t *testing.T) {
	_, l, s := jointAdmissionFixture(t, 3)
	release := model.BeginSeatRelay(relayFixtureUser)
	require.NotNil(t, release)
	defer release()
	require.True(t, model.TryExclusiveSeatRelay(relayFixtureUser))
	r := jointAdmissionRouter(l, s, func(c *gin.Context) { c.Status(http.StatusNoContent) })
	request, body := jointAdmissionRequest(context.Background())
	response := httptest.NewRecorder()
	r.ServeHTTP(response, request)
	require.Equal(t, http.StatusTooManyRequests, response.Code)
	require.Equal(t, "1", response.Header().Get("Retry-After"))
	require.Zero(t, body.reads.Load())
	assertNoJointBodyReservation(t, s)
}

func TestJointRelayCompressedLengthIsUnknownUntilRead(t *testing.T) {
	_, l, s := jointAdmissionFixture(t, 3)
	r := jointAdmissionRouter(l, s, func(c *gin.Context) {
		require.EqualValues(t, -1, c.Request.ContentLength)
		require.NotNil(t, admission.FromContext(c.Request.Context()))
		require.Zero(t, s.Snapshot().Live.TotalBytes)
		c.Status(http.StatusNoContent)
	})
	request, body := jointAdmissionRequest(context.Background())
	request.Header.Set("Content-Encoding", "gzip")
	response := httptest.NewRecorder()
	r.ServeHTTP(response, request)
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Zero(t, body.reads.Load(), "decoder read before the handler started")
	assertNoJointBodyReservation(t, s)
}

func TestRelayBodyAdmissionRouteScopes(t *testing.T) {
	router := gin.New()
	check := func(c *gin.Context) {
		if RelayBodyAdmissionRoute(c) {
			c.Status(204)
		} else {
			c.Status(200)
		}
	}
	router.POST("/v1/responses", check)
	router.GET("/v1/realtime", check)
	router.POST("/v1/images/edits", check)
	router.GET("/v1beta/models", check)
	router.POST("/v1beta/models/*path", check)
	router.POST("/pg/chat/completions", check)
	for _, sample := range []struct {
		method, path string
		want         int
	}{
		{"POST", "/v1/responses", 204},
		{"GET", "/v1/realtime", 200},
		{"GET", "/v1beta/models", 200},
		{"POST", "/v1/images/edits", 200},
		{"POST", "/v1beta/models/gemini:generateContent", 204},
		{"POST", "/v1beta/models/gemini:streamGenerateContent", 204},
		{"POST", "/v1beta/models/gemini:embedContent", 200},
		{"POST", "/pg/chat/completions", 204},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(sample.method, sample.path, strings.NewReader("")))
		require.Equal(t, sample.want, w.Code)
	}
}
