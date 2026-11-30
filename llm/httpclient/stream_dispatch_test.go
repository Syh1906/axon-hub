package httpclient

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

type replayAfterDisconnect struct {
	t          *testing.T
	disconnect context.CancelFunc
}

func (r replayAfterDisconnect) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	body, err := req.GetBody()
	require.NoError(r.t, err)
	defer body.Close()
	r.disconnect()
	data, err := io.ReadAll(body)
	require.Empty(r.t, data)
	return nil, err
}

func TestStreamDispatchRejectsBodyReopenedBeforeDisconnect(t *testing.T) {
	client, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	wire, stop := context.WithCancel(t.Context())
	defer stop()
	wire = WithStreamDispatchGuard(wire, client.Err, stop)
	hc := NewHttpClientWithClient(&http.Client{Transport: replayAfterDisconnect{t, disconnect}})
	_, err := hc.DoStream(wire, &Request{Method: "POST", URL: "http://example.invalid", Body: []byte("original")})
	require.ErrorIs(t, err, context.Canceled)
}
