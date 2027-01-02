package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSeatAccessBlocksQueuedAndLegacyAdmissionWithExistingKeys(t *testing.T) {
	t.Setenv("NEWAPI_SEAT_RESET_V2_ACTOR", "123")
	db, limiter, scheduler := jointAdmissionFixture(t, 3)
	require.NoError(t, db.AutoMigrate(&model.SeatAccessPolicy{}))
	setAccess := func(revision, until int64) {
		_, err := model.PutSeatAccess(t.Context(), relayFixtureUser, 123, common.RoleAdminUser,
			model.SeatAccessInput{SeatID: 882, ExpectedGroup: relayFixtureGroup, Revision: revision, EffectiveUntil: until, Enabled: true})
		require.NoError(t, err)
	}
	setAccess(0, time.Now().Add(time.Hour).Unix())

	hold := limiter.acquire(t.Context(), relayFixtureUser, relayFixturePath)
	require.NotZero(t, hold.lease.id)
	defer func() {
		if hold.lease.id != 0 {
			limiter.release(hold.lease)
		}
	}()
	queuedRouter := jointAdmissionRouter(limiter, scheduler, func(c *gin.Context) { c.Status(http.StatusNoContent) })
	request, body := jointAdmissionRequest(t.Context())
	queued := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); queuedRouter.ServeHTTP(queued, request) }()
	waitForJointSeatQueue(t, limiter)
	setAccess(1, time.Now().Unix())
	limiter.release(hold.lease)
	hold.lease.id = 0
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("queued request did not finish")
	}
	require.Equal(t, http.StatusForbidden, queued.Code, queued.Body.String())
	require.Contains(t, queued.Body.String(), "seat_access_inactive")
	require.Zero(t, body.reads.Load())
	assertNoJointBodyReservation(t, scheduler)

	newKey := model.Token{UserId: relayFixtureUser, Key: "newseataccessfixture", Group: relayFixtureGroup, UnlimitedQuota: true, ExpiredTime: -1}
	require.NoError(t, db.Create(&newKey).Error)
	legacy := gin.New()
	legacy.POST("/image", TokenAuth(), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	for _, key := range []string{relayFixtureKey, newKey.Key} {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/image", nil)
		req.Header.Set("Authorization", "Bearer sk-"+key)
		w := httptest.NewRecorder()
		legacy.ServeHTTP(w, req)
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "seat_access_inactive")
	}
	setAccess(2, time.Now().Add(time.Hour).Unix())
	req, _ := jointAdmissionRequest(t.Context())
	renewed := httptest.NewRecorder()
	queuedRouter.ServeHTTP(renewed, req)
	require.Equal(t, http.StatusNoContent, renewed.Code, renewed.Body.String())
}
