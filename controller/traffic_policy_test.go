package controller

import (
	"bytes"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/seatpace"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestTrafficSeatPacing(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}))
	oldMap := common.OptionMap
	common.OptionMap = map[string]string{}
	defer func() { common.OptionMap = oldMap }()
	path := filepath.Join(t.TempDir(), "config")
	t.Setenv(seatpace.ConfigEnv, path)
	defer seatpace.Default.Configure(nil)
	r := gin.New()
	r.PUT("/", CarpoolTrafficPolicy)
	cfg := seatpace.Defaults()
	cfg.Mode = "observe"
	cfg.MaxMS = 15000
	cfg.Tier2.Delay[1] = 15000
	cfg.Tier1.Gap = 15000
	req := func(code int) {
		data, _ := common.Marshal(gin.H{"seat_pacing": cfg})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("PUT", "/", bytes.NewReader(data)))
		require.Equal(t, code, w.Code)
	}
	req(200)
	require.NotEmpty(t, common.OptionMap[model.SeatPacingKey])
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	cfg.Mode = "off"
	cfg.MaxMS++
	req(400)
	cfg.MaxMS--
	cfg.Tier1.Gap++
	req(400)
	cfg.Tier1.Gap--
	cfg.Tier2.Delay[1]++
	req(400)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, "observe", seatpace.Default.Snapshot().Mode)
}
