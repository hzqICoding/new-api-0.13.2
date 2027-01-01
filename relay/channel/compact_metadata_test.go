package channel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/internal/compaction"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type compactMetadataAdaptor struct {
	Adaptor
	path string
}

func (a compactMetadataAdaptor) GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	return info.ChannelBaseUrl + a.path, nil
}

func (compactMetadataAdaptor) SetupRequestHeader(*gin.Context, *http.Header, *relaycommon.RelayInfo) error {
	return nil
}

func TestCompactTurnMetadataForwardedToCodex(t *testing.T) {
	service.InitHttpClient()
	client := service.GetHttpClient()
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	metadata := []string{`{"request_kind":"compaction","compaction":{"implementation":"responses_compaction_v2"}}`, `{"other":true}`}
	for _, path := range []string{"/v1/responses", "/v1/responses/compact"} {
		for _, baseURL := range []string{"http://codex2api:8080", "https://api.example.test"} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			for _, value := range metadata {
				c.Request.Header.Add(compaction.TurnMetadataHeader, value)
			}
			client.Transport = traceTransport(func(req *http.Request) (*http.Response, error) {
				require.Equal(t, path, req.URL.Path)
				if baseURL == "http://codex2api:8080" {
					require.Equal(t, metadata, req.Header.Values(compaction.TurnMetadataHeader))
				} else {
					require.Empty(t, req.Header.Values(compaction.TurnMetadataHeader))
				}
				return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: baseURL}}
			result, err := DoApiRequest(compactMetadataAdaptor{path: path}, c, info, strings.NewReader("{}"))
			require.NoError(t, err)
			require.NoError(t, result.Body.Close())
		}
	}
}
