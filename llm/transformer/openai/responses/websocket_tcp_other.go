//go:build !linux

package responses

import (
	"net"
	"time"

	"github.com/looplj/axonhub/llm/httpclient"
)

// The Linux TCP_INFO counter layout and SIOCOUTQ semantics are platform-specific.
func measureWebSocketTCP(net.Conn, time.Time, *httpclient.WebSocketWriteTiming) func() { return nil }
