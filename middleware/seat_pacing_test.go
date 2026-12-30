package middleware

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/QuantumNous/new-api/internal/seatpace"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func pacingFixture(t *testing.T, delay int) (*gorm.DB, *carpoolLimiter, *admission.Scheduler, *seatpace.Engine) {
	t.Helper()
	db, l, s := jointAdmissionFixture(t, 3)
	require.NoError(t, db.AutoMigrate(&model.SeatWalletOperation{}, &model.SeatWalletEvent{}))
	require.NoError(t, db.Model(&model.User{}).Where("id=?", relayFixtureUser).Update("quota", 900000).Error)
	now := time.Now()
	var advanced atomic.Bool
	engine := seatpace.New(func() time.Time {
		if advanced.Load() {
			return time.Now()
		}
		return now.Add(-90 * time.Minute)
	})
	require.NoError(t, engine.Configure([]byte(fmt.Sprintf(`{"mode":"observe","enforce_user_ids":[8061],"tier2":{"delay_ms_range":[%d,%d]}}`, delay, delay))))
	done := engine.Begin(relayFixtureUser, relayFixtureGroup)
	advanced.Store(true)
	done()
	for range 500 {
		engine.Begin(relayFixtureUser, relayFixtureGroup)()
	}
	prior := relayPacer
	relayPacer = engine
	t.Cleanup(func() { relayPacer = prior })
	return db, l, s, engine
}

func assertPacingUnoccupied(t *testing.T, db *gorm.DB, l *carpoolLimiter, s *admission.Scheduler) {
	t.Helper()
	assertNoJointBodyReservation(t, s)
	l.mu.Lock()
	u := l.users[relayFixtureUser]
	empty := u == nil || u.inflight == 0 && len(u.waiters) == 0
	l.mu.Unlock()
	require.True(t, empty)
	require.False(t, model.TryExclusiveSeatRelay(relayFixtureUser))
	var n int64
	require.NoError(t, db.Model(&model.SeatWalletOperation{}).Count(&n).Error)
	require.Zero(t, n)
	require.NoError(t, db.Model(&model.SeatWalletEvent{}).Count(&n).Error)
	require.Zero(t, n)
}

func TestPacingCancelAndQueueLimit(t *testing.T) {
	db, l, s, e := pacingFixture(t, 5000)
	var hit atomic.Bool
	r := jointAdmissionRouter(l, s, func(c *gin.Context) { hit.Store(true) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 10)
	for range 10 {
		go func() {
			req, _ := jointAdmissionRequest(ctx)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			done <- w.Code
		}()
	}
	require.Eventually(t, func() bool { return e.Snapshot().Waiting == 10 }, 3*time.Second, time.Millisecond)
	assertPacingUnoccupied(t, db, l, s)
	require.Zero(t, e.Snapshot().InFlight)
	req, b := jointAdmissionRequest(ctx)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, 429, w.Code)
	require.NotContains(t, w.Body.String(), relayFixtureKey)
	require.Zero(t, b.reads.Load())
	cancel()
	for range 10 {
		select {
		case status := <-done:
			require.NotEqual(t, 429, status)
		case <-time.After(time.Second):
			t.Fatal("late cancellation")
		}
	}
	require.False(t, hit.Load())
	require.Zero(t, e.Snapshot().Waiting)
	require.EqualValues(t, 10, e.Snapshot().Cancelled)
	assertPacingUnoccupied(t, db, l, s)
}

func TestPacingWakeRevalidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		change func(*gorm.DB) error
	}{
		{"disabled key", 401, func(db *gorm.DB) error {
			return db.Model(&model.Token{}).Where("id=?", relayFixtureToken).Update("status", common.TokenStatusDisabled).Error
		}},
		{"deleted key", 401, func(db *gorm.DB) error { return db.Delete(&model.Token{}, relayFixtureToken).Error }},
		{"paused user", 403, func(db *gorm.DB) error {
			return db.Model(&model.User{}).Where("id=?", relayFixtureUser).Update("status", common.UserStatusDisabled).Error
		}},
		{"moving key", 503, func(db *gorm.DB) error {
			return db.Model(&model.Token{}).Where("id=?", relayFixtureToken).Update("status", model.TokenStatusSeatTransfer).Error
		}},
		{"transfer prepared", 503, func(db *gorm.DB) error {
			return db.Create(&model.SeatTransferOperation{ID: "pacing", UserID: relayFixtureUser, State: "prepared"}).Error
		}},
		{"replaced key", 503, func(db *gorm.DB) error {
			return db.Model(&model.Token{}).Where("id=?", relayFixtureToken).Update("id", relayFixtureToken+1).Error
		}},
		{"balance refresh", 204, func(db *gorm.DB) error {
			return db.Model(&model.User{}).Where("id=?", relayFixtureUser).Update("quota", 0).Error
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, l, s, e := pacingFixture(t, 400)
			var reached atomic.Bool
			r := jointAdmissionRouter(l, s, func(c *gin.Context) {
				reached.Store(true)
				// Free and paid models share admission. The actual model price is
				// resolved later; the prior funded snapshot must never reach billing.
				if common.GetContextKeyInt(c, constant.ContextKeyUserQuota) != 0 {
					c.AbortWithStatus(500)
					return
				}
				c.Status(204)
			})
			req, _ := jointAdmissionRequest(t.Context())
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { defer close(done); r.ServeHTTP(w, req) }()
			require.Eventually(t, func() bool { return e.Snapshot().Waiting == 1 }, time.Second, time.Millisecond)
			assertPacingUnoccupied(t, db, l, s)
			require.NoError(t, tc.change(db))
			<-done
			require.Equal(t, tc.code, w.Code)
			require.Equal(t, tc.code == 204, reached.Load())
			assertPacingUnoccupied(t, db, l, s)
		})
	}
}

func TestPacingProtocolScopeAndLog(t *testing.T) {
	db, l, s, e := pacingFixture(t, 75)
	require.NoError(t, e.Configure([]byte(`{"mode":"observe"}`)))
	for _, route := range []string{"/v1/responses", "/v1/responses/compact", "/v1/messages", "/v1/chat/completions", "/v1/completions", "/v1beta/models/*path", "/v1/models/*path", "/v1/audio/transcriptions", "/v1/images/generations", "/v1/images/edits", "/v1/embeddings", "/v1/moderations", "/v1/rerank", "/v1/realtime", "/v1/videos", "/suno/submit/:action", "/mj/submit/imagine", "/kling/v1/videos/text2video", "/jimeng/"} {
		t.Run(route, func(t *testing.T) {
			r := gin.New()
			method := http.MethodPost
			if route == "/v1/realtime" {
				method = http.MethodGet
			}
			r.Use(DecompressRequestMiddleware(), BodyStorageCleanup())
			r.Handle(method, route, RelayTokenAuth(), func(c *gin.Context) {
				raw, ok := c.Get(pendingRelayIdentityKey)
				require.True(t, ok)
				l.jointRelayAdmission(c, s, raw.(*relayIdentity), true)
			}, func(c *gin.Context) {
				d, ok := pacingDecision(c)
				require.True(t, ok)
				require.Equal(t, 2, d.Tier)
				require.Zero(t, d.ActualMS)
				require.Equal(t, RelayBodyAdmissionRoute(c), admission.FromContext(c.Request.Context()) != nil)
				defer beginPacedExecution(c)()
				require.Equal(t, 1, e.Snapshot().InFlight)
				other := map[string]any{"cache_tokens": 12}
				entry := model.BuildConsumeLog(c, relayFixtureUser, model.RecordConsumeLogParams{Other: other, Quota: 123})
				require.Equal(t, 123, entry.Quota)
				require.JSONEq(t, `{"cache_tokens":12,"pacing_tier":2}`, entry.Other)
				require.Len(t, other, 1)
				c.Status(204)
			})
			path := strings.ReplaceAll(strings.ReplaceAll(route, "*path", "fixture:generateContent"), ":action", "music")
			req := httptest.NewRequest(method, path, nil)
			switch route {
			case "/v1/messages":
				req.Header.Set("x-api-key", "sk-"+relayFixtureKey)
			case "/v1beta/models/*path":
				req.Header.Set("x-goog-api-key", "sk-"+relayFixtureKey)
			case "/v1/realtime":
				req.Header.Set("Sec-WebSocket-Protocol", "realtime,openai-insecure-api-key.sk-"+relayFixtureKey)
			default:
				req.Header.Set("Authorization", "Bearer sk-"+relayFixtureKey)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Equal(t, 204, w.Code)
			require.Zero(t, e.Snapshot().InFlight)
			assertPacingUnoccupied(t, db, l, s)
		})
	}
	require.NoError(t, e.Configure([]byte(`{"mode":"observe","enforce_user_ids":[8061],"tier2":{"delay_ms_range":[40,40]}}`)))
	r := jointAdmissionRouter(l, s, func(c *gin.Context) {
		d, _ := pacingDecision(c)
		require.GreaterOrEqual(t, d.ActualMS, int64(40))
		entry := model.BuildConsumeLog(c, relayFixtureUser, model.RecordConsumeLogParams{})
		require.JSONEq(t, fmt.Sprintf(`{"pacing_tier":2,"pacing_ms":%d}`, d.ActualMS), entry.Other)
		require.NotContains(t, entry.Other, relayFixtureKey)
		c.Status(204)
	})
	req, _ := jointAdmissionRequest(t.Context())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, 204, w.Code)
}

func TestPacingTaskAndFetchSeparation(t *testing.T) {
	_, _, _, e := pacingFixture(t, 30)
	for _, tc := range []struct {
		path     string
		billable bool
	}{
		{"/suno/submit/music", true}, {"/suno/fetch", false}, {"/mj/task/list-by-condition", false},
		{"/v1/files", false}, {"/v1/videos", true}, {"/jimeng/?Action=CVSync2AsyncGetResult", false},
	} {
		r := gin.New()
		r.POST(strings.Split(tc.path, "?")[0], RelayTokenAuth(), TaskSeatAdmission(), SelectedSeatRPM(), func(c *gin.Context) {
			_, paced := pacingDecision(c)
			require.Equal(t, tc.billable, paced)
			require.Nil(t, admission.FromContext(c.Request.Context()))
			defer beginPacedExecution(c)()
			require.Equal(t, tc.billable, e.Snapshot().InFlight == 1)
			c.Status(204)
		})
		req := httptest.NewRequest(http.MethodPost, tc.path, nil)
		req.Header.Set("Authorization", "Bearer sk-"+relayFixtureKey)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, 204, w.Code)
		require.Zero(t, e.Snapshot().InFlight)
	}
}
