package relay

import (
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// Start the durable dispatch boundary only after request conversion, body
// budgeting and local validation succeeded. Cover SDK-based adaptors as
// well as HTTP and WebSocket transports, without replacing the adaptor or
// changing its type assertions.
func requestWithWallet(adaptor channel.Adaptor, c *gin.Context, info *relaycommon.RelayInfo, body io.Reader) (any, error) {
	if service.DurableWalletID(info) == "" {
		return adaptor.DoRequest(c, info, body)
	}
	if err := service.WalletDispatch(info, info.ChannelId); err != nil {
		return nil, err
	}
	resp, err := adaptor.DoRequest(c, info, body)
	if err != nil {
		return resp, err
	}
	switch r := resp.(type) {
	case *http.Response:
		if r != nil {
			if err := service.WalletResponse(info, r.StatusCode); err != nil {
				if r.Body != nil {
					_ = r.Body.Close()
				}
				return nil, err
			}
		}
	case *websocket.Conn:
		if r != nil {
			if err := service.WalletResponse(info, http.StatusSwitchingProtocols); err != nil {
				_ = r.Close()
				return nil, err
			}
		}
	}
	return resp, nil
}
