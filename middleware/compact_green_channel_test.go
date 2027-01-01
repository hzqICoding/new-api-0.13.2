package middleware

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/QuantumNous/new-api/model"
	"github.com/andybalholm/brotli"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const compactFixtureCheckpoint = "You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will resume the task.\n\nInclude:\n- Current progress and key decisions made\n- Important context, constraints, or user preferences\n- What remains to be done (clear next steps)\n- Any critical data, examples, or references needed to continue\n\nBe concise, structured, and focused on helping the next LLM seamlessly continue the work."
const compactFixtureMetadata = `{"request_kind":"compaction","compaction":{"implementation":"responses_compaction_v2"}}`

type jsonPadding struct{}

func (jsonPadding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func TestCompactGreenChannelNewAPI(t *testing.T) {
	db, limiter, scheduler := jointAdmissionFixture(t, 3)
	old := constant.MaxRequestBodyMB
	constant.MaxRequestBodyMB = 64
	t.Cleanup(func() { constant.MaxRequestBodyMB = old })
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.SeatWalletOperation{}, &model.SeatWalletEvent{}))
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", relayFixtureUser).Updates(map[string]any{
		"role": common.RoleAdminUser, "quota": 500_000,
	}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: 81, Status: common.ChannelStatusEnabled, Name: "local fixture", Key: "fixture"}).Error)
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "true")

	var selections, forwarded int
	r := gin.New()
	r.Use(DecompressRequestMiddleware(), BodyStorageCleanup(), func(c *gin.Context) {
		c.Next()
		if common.GetContextKeyInt(c, constant.ContextKeyChannelId) != 0 {
			selections++
		}
	})
	for _, path := range []string{"/v1/responses", "/v1/responses/compact", "/v1/chat/completions"} {
		r.POST(path, RelayTokenAuth(), func(c *gin.Context) {
			identity := c.MustGet(pendingRelayIdentityKey).(*relayIdentity)
			limiter.jointRelayAdmission(c, scheduler, identity, true)
		}, Distribute(), func(c *gin.Context) {
			// Exercise the actual attempt and rewrite reservations while the
			// input is retained. Stub the upstream and billing success.
			storage, err := common.GetBodyStorage(c)
			require.NoError(t, err)
			require.NoError(t, common.PrepareRelayAttempt(c, storage.Size() > admission.RegularBodyLimit))
			if storage.Size() > admission.RegularBodyLimit {
				body, err := storage.Bytes()
				require.NoError(t, err)
				_, err = common.RewriteRelay(c, body, func(in []byte) ([]byte, error) { return in, nil })
				require.NoError(t, err)
			}
			forwarded++
			c.JSON(http.StatusOK, gin.H{"size": storage.Size()})
		})
	}

	checkpointJSON, err := common.Marshal(compactFixtureCheckpoint)
	require.NoError(t, err)
	checkpointInput := `[{"type":"message","role":"user","content":[{"type":"input_text","text":` + string(checkpointJSON) + `}]}]`
	ordinary := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"please compact"}]}]`
	const normalMessage = "会话上下文或附件体积已超过 64 MiB 上限，请先执行 /compact 压缩上下文，或新开会话后重试。"
	const hardMessage = "单次请求体积已超过 96 MiB 硬上限，无法继续远程压缩，请新开会话或清理超大图片/附件后重试。"
	for _, tc := range []struct {
		name, path, input, extra, header, encoding, message string
		size, status                                        int
	}{
		{name: "ordinary64", path: "/v1/responses", input: ordinary, size: 64, status: 200},
		{name: "checkpoint without metadata", path: "/v1/responses", input: checkpointInput, size: 68, status: 413, message: normalMessage},
		{name: "forged header", path: "/v1/responses", input: ordinary, header: compactFixtureMetadata, size: 68, status: 413, message: normalMessage},
		{name: "ordinary with compacted history", path: "/v1/responses", input: `[{"type":"compaction","encrypted_content":"prior"},{"role":"user","content":"next"}]`, size: 68, status: 413, message: normalMessage},
		{name: "dedicated68", path: "/v1/responses/compact", input: ordinary, size: 68, status: 200, header: compactFixtureMetadata},
		{name: "inline header68", path: "/v1/responses", input: checkpointInput, header: compactFixtureMetadata, size: 68, status: 200},
		{name: "inline body68 gzip", path: "/v1/responses", input: checkpointInput, extra: `,"client_metadata":{"x-codex-turn-metadata":` + compactFixtureMetadata + `}`, encoding: "gzip", size: 68, status: 200},
		{name: "structured trigger68", path: "/v1/responses", input: `[{"role":"user","content":"previous"},{"type":"compaction_trigger"}]`, size: 68, status: 200},
		{name: "dedicated96", path: "/v1/responses/compact", input: ordinary, size: 96, status: 200},
		{name: "dedicated97", path: "/v1/responses/compact", input: ordinary, size: 97, status: 413, message: hardMessage},
		{name: "gzip97", path: "/v1/responses", input: checkpointInput, header: compactFixtureMetadata, size: 97, status: 413, encoding: "gzip", message: hardMessage},
		{name: "brotli97", path: "/v1/responses/compact", input: ordinary, size: 97, status: 413, encoding: "br", message: hardMessage},
		{name: "chat68", path: "/v1/chat/completions", input: ordinary, size: 68, status: 413, message: normalMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selections, forwarded = 0, 0
			jsonBody := `{"model":"gpt-5.5","input":` + tc.input + tc.extra + `}`
			length := int64(tc.size) * admission.MiB
			body := io.MultiReader(strings.NewReader(jsonBody), io.LimitReader(jsonPadding{}, length-int64(len(jsonBody))))
			if tc.encoding != "" {
				var compressed bytes.Buffer
				var writer io.WriteCloser
				if tc.encoding == "gzip" {
					writer, err = gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
					require.NoError(t, err)
				} else {
					writer = brotli.NewWriterLevel(&compressed, 1)
				}
				_, err := io.Copy(writer, body)
				require.NoError(t, err)
				require.NoError(t, writer.Close())
				length = int64(compressed.Len())
				body = &compressed
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, body)
			req.ContentLength = length
			req.Header.Set("Authorization", "Bearer sk-"+relayFixtureKey+"-81")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", tc.encoding)
			req.Header.Set("X-Codex-Turn-Metadata", tc.header)
			res := httptest.NewRecorder()
			r.ServeHTTP(res, req)
			require.Equal(t, tc.status, res.Code, res.Body.String())
			if tc.status == 200 {
				require.Equal(t, 1, selections)
				require.Equal(t, 1, forwarded)
			} else {
				require.Equal(t, "application/json; charset=utf-8", res.Header().Get("Content-Type"))
				expected, err := common.Marshal(gin.H{"error": gin.H{"message": tc.message, "type": "invalid_request_error", "param": nil, "code": "request_too_large"}})
				require.NoError(t, err)
				require.JSONEq(t, string(expected), res.Body.String())
				require.Zero(t, selections)
				require.Zero(t, forwarded)
				assertCompactWalletUntouched(t, db)
			}
			assertNoJointBodyReservation(t, scheduler)
		})
	}

	for _, coding := range []string{"", "gzip", "br"} {
		body := &relayAdmissionBody{}
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", body)
		req.Header.Set("Content-Encoding", coding)
		req.Header.Set("Authorization", "Bearer invalid-token")
		req.ContentLength = 68 * admission.MiB
		res := httptest.NewRecorder()
		r.ServeHTTP(res, req)
		require.Equal(t, http.StatusUnauthorized, res.Code, fmt.Sprintf("encoding %q", coding))
		require.Zero(t, body.reads.Load())
	}
}

func assertCompactWalletUntouched(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, table := range []any{&model.SeatWalletOperation{}, &model.SeatWalletEvent{}} {
		var count int64
		require.NoError(t, db.Model(table).Count(&count).Error)
		require.Zero(t, count)
	}
	var user model.User
	require.NoError(t, db.First(&user, relayFixtureUser).Error)
	require.Equal(t, 500_000, user.Quota)
}

func TestCompactCandidateQueueAndCopies(t *testing.T) {
	// A second candidate can queue, but a regular caller keeps the 64 MiB cap.
	s := admission.New()
	require.NoError(t, s.Configure(admission.Config{Mode: admission.Enforce, ThresholdMiB: 16}))
	ctx := t.Context()
	current, err := s.AcquireForBody(ctx, 1, 96*admission.MiB, time.Time{}, true)
	require.NoError(t, err)
	release1, err := current.ReserveCopy(96 * admission.MiB)
	require.NoError(t, err)
	release2, err := current.ReserveCopy(96 * admission.MiB)
	require.NoError(t, err)
	_, err = current.ReserveCopy(1)
	require.ErrorIs(t, err, admission.ErrCapacity)
	_, err = s.Acquire(ctx, 2, 68*admission.MiB, time.Time{})
	require.True(t, errors.Is(err, admission.ErrTooLarge))
	type result struct {
		ticket *admission.Ticket
		err    error
	}
	done := make(chan result, 1)
	go func() {
		ticket, err := s.AcquireForBody(ctx, 3, 68*admission.MiB, time.Time{}, true)
		done <- result{ticket, err}
	}()
	require.Eventually(t, func() bool { return s.Snapshot().Live.Queued == 1 }, time.Second, time.Millisecond)
	require.Equal(t, 1, s.Snapshot().Live.XLParsing)
	current.Headers()
	require.Equal(t, 1, s.Snapshot().Live.Queued, "retained large copies still own the compact workspace")
	release2()
	release1()
	current.Close()
	next := <-done
	require.NoError(t, next.err)
	next.ticket.Close()
	assertNoJointBodyReservation(t, s)
}
