package httpclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
)

type streamDispatchKey struct{}

// WithStreamDispatchGuard lets an existing response continue after downstream cancellation.
// Each subsequent HTTP dispatch, including a replay of the body, checks the original caller.
func WithStreamDispatchGuard(ctx context.Context, check func() error, stop context.CancelFunc) context.Context {
	ctx = context.WithValue(ctx, streamDispatchKey{}, check)
	verify := func() {
		if check() != nil {
			stop()
		}
	}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { verify() },
		GotConn: func(httptrace.GotConnInfo) { verify() },
	})
}

// HTTP/2 may acquire a replacement body before waiting to retry the stream.
type streamReplayBody struct {
	io.ReadCloser
	check func() error
}

func (b *streamReplayBody) Read(p []byte) (int, error) {
	if b.check != nil {
		if err := b.check(); err != nil {
			return 0, err
		}
		b.check = nil
	}
	return b.ReadCloser.Read(p)
}

type guardedStreamTransport struct {
	http.RoundTripper
	check func() error
}

func (t guardedStreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.check(); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	if reopen := req.GetBody; reopen != nil {
		req = req.WithContext(req.Context())
		req.GetBody = func() (io.ReadCloser, error) {
			if err := t.check(); err != nil {
				return nil, err
			}
			body, err := reopen()
			if err != nil {
				return nil, err
			}
			return &streamReplayBody{body, t.check}, nil
		}
	}
	return t.RoundTripper.RoundTrip(req)
}

func streamDispatchClient(client *http.Client, ctx context.Context) *http.Client {
	check, _ := ctx.Value(streamDispatchKey{}).(func() error)
	_, managed := client.Transport.(*recoveringTransport)
	if check == nil || managed {
		return client
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	clone := *client
	clone.Transport = guardedStreamTransport{transport, check}
	return &clone
}
