package channel

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type codexPersistentHTTPAdaptor struct {
	Adaptor
}

func (codexPersistentHTTPAdaptor) GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	return info.ChannelBaseUrl + "/v1/responses", nil
}

func (codexPersistentHTTPAdaptor) SetupRequestHeader(*gin.Context, *http.Header, *relaycommon.RelayInfo) error {
	return nil
}

func TestCodexPersistentRequestBindsClientCancellation(t *testing.T) {
	service.InitHttpClient()
	client := service.GetHttpClient()
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })

	for _, test := range []struct {
		name, baseURL, model, effort string
		bindCancellation             bool
	}{
		{"Astra", "http://codex2api:8080", "gpt-6.3-astra", "disabled", true},
		{"dated Astra", "http://codex2api:8080", "gpt-6.3-astra-2026-12-01", "persistent", true},
		{"Astra high", "http://codex2api:8080", "gpt-6.3-astra", "high", false},
		{"legacy model", "http://codex2api:8080", "gpt-6.2-astra", "disabled", false},
		{"unrecognized model suffix", "http://codex2api:8080", "gpt-6.3-astra-preview", "disabled", false},
		{"untrusted destination", "http://codex2api.example.test:8080", "gpt-6.3-astra", "disabled", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"model":"` + test.model + `","input":"fixture","reasoning":{"effort":"` + test.effort + `"}}`
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx, cancel := context.WithCancel(context.Background())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)).WithContext(ctx)
			cancel()
			transportCalled := false
			var transportErr error
			client.Transport = traceTransport(func(req *http.Request) (*http.Response, error) {
				transportCalled = true
				transportErr = req.Context().Err()
				if transportErr != nil {
					return nil, transportErr
				}
				return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: test.baseURL}}
			response, err := DoApiRequest(codexPersistentHTTPAdaptor{}, c, info, bytes.NewBufferString(body))
			require.True(t, transportCalled)
			if test.bindCancellation {
				require.ErrorIs(t, transportErr, context.Canceled)
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				_ = response.Body.Close()
				require.False(t, info.CodexPersistentRequest)
			}
		})
	}
}
