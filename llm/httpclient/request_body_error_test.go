package httpclient

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func TestRequestBodyFailurePriorityAndStage(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tt := range []struct {
		name   string
		err    error
		ctx    context.Context
		status int
		code   string
	}{
		{"dictionary", errors.Join(ErrPeerDictionaryMiss, ErrRequestBodyTooLarge), canceled, 409, "peer_dictionary_miss"},
		{"size", bodyError(RequestBodyRead, &http.MaxBytesError{Limit: 1}), canceled, 413, "request_body_too_large"},
		{"capacity", bodyError(RequestBodyRead, ErrBodyBudget), canceled, 503, "request_body_capacity_exhausted"},
		{"timeout", bodyError(RequestBodyRead, context.DeadlineExceeded), t.Context(), 408, "request_body_timeout"},
		{"canceled", bodyError(RequestBodyAdmission, context.Canceled), canceled, 0, "request_body_canceled"},
		{"incomplete", bodyError(RequestBodyRead, io.ErrUnexpectedEOF), t.Context(), 400, "request_body_incomplete"},
		{"decode", bodyError(RequestBodyDecode, io.ErrUnexpectedEOF), t.Context(), 400, "request_body_invalid_encoding"},
		{"internal", bodyError(RequestBodyRead, errors.New("private detail")), t.Context(), 500, "request_body_internal_error"},
		{"upstream_cancel", context.Canceled, canceled, 500, "request_body_internal_error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyRequestBodyError(tt.ctx, tt.err)
			require.Equal(t, tt.status, got.StatusCode)
			require.Equal(t, tt.code, got.Code)
			require.Equal(t, tt.status == 0, got.Canceled)
			require.NotContains(t, got.Message, "private detail")
		})
	}
}

func TestRequestBodyChunkFormatOverTCP(t *testing.T) {
	cache := new(PeerDictionaries)
	offer := strings.Repeat("a", 64)
	seedBody := bytes.Repeat([]byte("dictionary fixture "), 2000)
	seed := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(seedBody))
	seed.Header.Set(PeerOffer, offer)
	headers := make(http.Header)
	require.NoError(t, cache.Receive(seed, headers, "caller", nil))
	base := headers.Get(PeerAck)
	for _, mode := range []string{"direct", "inspect", "dictionary"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var err error
				switch mode {
				case "dictionary":
					err = cache.Receive(r, w.Header(), "caller", nil)
				case "inspect":
					_, cached := InspectRequestBody(r)
					_, err = ReadHTTPRequest(r)
					if cached == nil || err != cached {
						t.Error("handler did not retain cached chunk failure")
					}
				default:
					_, err = ReadHTTPRequest(r)
				}
				failure := ClassifyRequestBodyError(r.Context(), err)
				if failure.Canceled {
					t.Error("malformed live upload was classified as disconnected")
					return
				}
				http.Error(w, failure.Code, failure.StatusCode)
			}))
			defer server.Close()
			for _, wire := range []string{
				"g\r\n", "\r\n", "10000000000000000\r\n", "1\na\r\n", "1\rX\r\n", "1\r\naXX", strings.Repeat("1", 4096) + "\r\n",
				"0\r\nbad-trailer\r\n\r\n", "0\r\nTrailer-Field: " + strings.Repeat("x", 4096) + "\r\n\r\n",
			} {
				conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
				require.NoError(t, err)
				require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
				extra := ""
				if mode == "dictionary" {
					extra = fmt.Sprintf("Content-Encoding: %s\r\n%s: %s\r\n%s: %s\r\n", PeerEncoding, PeerOffer, offer, PeerBase, base)
				}
				_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: local\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n%s\r\n%s", extra, wire)
				require.NoError(t, err)
				response, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				body, readErr := io.ReadAll(response.Body)
				response.Body.Close()
				conn.Close()
				require.NoError(t, readErr)
				require.Equal(t, http.StatusBadRequest, response.StatusCode, string(body))
				require.Contains(t, string(body), "request_body_incomplete")
			}
		})
	}
}

func TestChunkedBodyUnknownReadFailureRemainsInternal(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		for _, message := range []string{"private disk failure", "unexpected application decoder error", "invalid byte in chunk length"} {
			if chunked && message == "invalid byte in chunk length" {
				continue
			}
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			if chunked {
				r.TransferEncoding = []string{"chunked"}
			}
			cause := errors.New(message)
			err := requestBodyReadError(r, cause)
			require.ErrorIs(t, err, cause)
			require.Equal(t, http.StatusInternalServerError, ClassifyRequestBodyError(r.Context(), err).StatusCode)
		}
	}
}

func TestRequestBodyBinaryEncodingsOverTLS(t *testing.T) {
	payload := bytes.Repeat([]byte{0, 255, 'a', '\r', '\n'}, 100)
	wires := map[string][]byte{"": payload}
	var gzipBody, deflateBody bytes.Buffer
	gz := gzip.NewWriter(&gzipBody)
	_, err := gz.Write(payload)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	wires["gzip"] = gzipBody.Bytes()
	zl := zlib.NewWriter(&deflateBody)
	_, err = zl.Write(payload)
	require.NoError(t, err)
	require.NoError(t, zl.Close())
	wires["deflate"] = deflateBody.Bytes()
	zs, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	wires["zstd"] = zs.EncodeAll(payload, nil)
	zs.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Inspect") == "1" {
			_, _ = InspectRequestBody(r)
		}
		request, err := ReadHTTPRequest(r)
		if err != nil {
			failure := ClassifyRequestBodyError(r.Context(), err)
			http.Error(w, failure.Code, failure.StatusCode)
			return
		}
		_, _ = w.Write(request.Body)
	}))
	defer server.Close()
	for encoding, wire := range wires {
		for _, chunked := range []bool{false, true} {
			for _, inspect := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/chunked=%t/inspect=%t", encoding, chunked, inspect), func(t *testing.T) {
					r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, bytes.NewReader(wire))
					require.NoError(t, err)
					r.Header.Set("Content-Encoding", encoding)
					if chunked {
						r.ContentLength = -1
					}
					if inspect {
						r.Header.Set("X-Inspect", "1")
					}
					res, err := server.Client().Do(r)
					require.NoError(t, err)
					defer res.Body.Close()
					got, err := io.ReadAll(res.Body)
					require.NoError(t, err)
					require.Equal(t, http.StatusOK, res.StatusCode)
					require.Equal(t, payload, got, "generic body reader must not require JSON")
				})
			}
		}
	}
}

func TestPeerDictionaryStreamingFailureStagesOverTCP(t *testing.T) {
	cache := new(PeerDictionaries)
	offer := strings.Repeat("a", 64)
	data := bytes.Repeat([]byte("dictionary fixture "), 2000)
	seed := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(data))
	seed.Header.Set(PeerOffer, offer)
	headers := make(http.Header)
	require.NoError(t, cache.Receive(seed, headers, "caller", nil))
	base := headers.Get(PeerAck)
	require.NotEmpty(t, base)
	wire, err := encodePeerBody(data, data)
	require.NoError(t, err)
	type observation struct {
		stage RequestBodyStage
		code  string
		err   error
	}
	observed := make(chan observation, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := cache.Receive(r, w.Header(), "caller", nil)
		failure := ClassifyRequestBodyError(r.Context(), err)
		observed <- observation{failure.Stage, failure.Code, err}
		if err != nil {
			if !failure.Canceled {
				w.WriteHeader(failure.StatusCode)
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	for _, chunked := range []bool{false, true} {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, bytes.NewReader(wire[:len(wire)/2]))
		require.NoError(t, err)
		r.Header.Set(PeerOffer, offer)
		r.Header.Set(PeerBase, base)
		r.Header.Set(PeerDigest, peerHash(data))
		r.Header.Set("Content-Encoding", PeerEncoding)
		if chunked {
			r.ContentLength = -1
		}
		res, err := server.Client().Do(r)
		require.NoError(t, err)
		res.Body.Close()
		require.Equal(t, http.StatusBadRequest, res.StatusCode)
		got := <-observed
		require.Equal(t, RequestBodyDecode, got.stage)
		require.Equal(t, "request_body_invalid_encoding", got.code)
	}
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: local\r\nContent-Length: %d\r\nContent-Encoding: %s\r\n%s: %s\r\n%s: %s\r\n%s: %s\r\n\r\n", len(wire), PeerEncoding, PeerOffer, offer, PeerBase, base, PeerDigest, peerHash(data))
	require.NoError(t, err)
	_, err = conn.Write(wire[:len(wire)/2])
	require.NoError(t, err)
	require.NoError(t, conn.(*net.TCPConn).CloseWrite())
	select {
	case got := <-observed:
		require.Equal(t, RequestBodyRead, got.stage)
		require.ErrorIs(t, got.err, io.ErrUnexpectedEOF)
	case <-time.After(time.Second):
		t.Fatal("dictionary decoder did not report interrupted wire body")
	}
}
