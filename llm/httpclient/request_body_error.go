package httpclient

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"slices"
	"syscall"
)

type RequestBodyStage string

const (
	RequestBodyAdmission RequestBodyStage = "admission"
	RequestBodyRead      RequestBodyStage = "read"
	RequestBodyDecode    RequestBodyStage = "decode"
	RequestBodyEncoding  RequestBodyStage = "encoding"
)

// RequestBodyError identifies failures before inference starts. Stage keeps a
// decoder's unexpected EOF distinct from an interrupted network upload.
type RequestBodyError struct {
	Stage RequestBodyStage
	Cause error
}

func (e *RequestBodyError) Error() string {
	return "request body " + string(e.Stage) + ": " + e.Cause.Error()
}
func (e *RequestBodyError) Unwrap() error { return e.Cause }

func bodyError(stage RequestBodyStage, err error) error {
	if err == nil {
		return nil
	}
	var existing *RequestBodyError
	if errors.As(err, &existing) {
		return err
	}
	return &RequestBodyError{Stage: stage, Cause: err}
}

type requestBodyFailureKey struct{}

// WithRequestBodyFailure defers rendering to the endpoint's protocol envelope.
func WithRequestBodyFailure(ctx context.Context, err error) context.Context {
	return context.WithValue(ctx, requestBodyFailureKey{}, err)
}

func RequestBodyFailureFromContext(ctx context.Context) error {
	err, _ := ctx.Value(requestBodyFailureKey{}).(error)
	return err
}

type RequestBodyFailure struct {
	StatusCode int
	Code       string
	Message    string
	Stage      RequestBodyStage
	Canceled   bool
}

// ClassifyRequestBodyError never returns wire payloads, encodings or internal
// error details. Only typed ingress failures can be classified as cancellation.
func ClassifyRequestBodyError(ctx context.Context, err error) RequestBodyFailure {
	result := RequestBodyFailure{StatusCode: http.StatusInternalServerError, Code: "request_body_internal_error", Message: "Unable to receive request body"}
	var body *RequestBodyError
	if errors.As(err, &body) {
		result.Stage = body.Stage
	}
	var tooLarge *http.MaxBytesError
	var network net.Error
	switch {
	case errors.Is(err, ErrPeerDictionaryMiss):
		result.StatusCode, result.Code, result.Message = http.StatusConflict, "peer_dictionary_miss", "Request body dictionary is unavailable"
	case errors.Is(err, ErrRequestBodyTooLarge), errors.As(err, &tooLarge):
		result.StatusCode, result.Code, result.Message = http.StatusRequestEntityTooLarge, "request_body_too_large", "Request body is too large"
	case errors.Is(err, ErrBodyBudget):
		result.StatusCode, result.Code, result.Message = http.StatusServiceUnavailable, "request_body_capacity_exhausted", "Gateway capacity for request bodies is exhausted"
	case body != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout()):
		result.StatusCode, result.Code, result.Message = http.StatusRequestTimeout, "request_body_timeout", "Timed out receiving request body"
	case body != nil && (errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled)):
		result.StatusCode, result.Code, result.Message, result.Canceled = 0, "request_body_canceled", "Client canceled request body upload", true
	case body != nil && body.Stage == RequestBodyRead && (errors.Is(err, errMalformedChunkedBody) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.As(err, &network) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)):
		result.StatusCode, result.Code, result.Message = http.StatusBadRequest, "request_body_incomplete", "Request body is incomplete"
	case body != nil && (body.Stage == RequestBodyDecode || body.Stage == RequestBodyEncoding):
		result.StatusCode, result.Code, result.Message = http.StatusBadRequest, "request_body_invalid_encoding", "Request body encoding is invalid or unsupported"
	}
	return result
}

var errMalformedChunkedBody = errors.New("malformed request transfer encoding")

func requestBodyReadError(r *http.Request, err error) error {
	return bodyError(RequestBodyRead, chunkedBodyError(slices.Contains(r.TransferEncoding, "chunked"), err))
}

func chunkedBodyError(chunked bool, err error) error {
	if !chunked || err == nil {
		return err
	}
	if _, ok := errors.AsType[textproto.ProtocolError](err); ok {
		return errors.Join(errMalformedChunkedBody, err)
	}
	// net/http/internal's chunk parser exposes these as unexported plain
	// errors, not a common type. Match only its exact format failures and
	// only at a known chunked wire-read boundary; other failures stay 500.
	switch err.Error() {
	case "malformed chunked encoding", "chunked line ends with bare LF", "invalid CR in chunked line",
		"header line too long", "empty hex number for chunk length", "invalid byte in chunk length",
		"http chunk length too large", "chunked encoding contains too much non-data",
		"http: unexpected EOF reading trailer", "http: suspiciously long trailer after chunked body":
		return errors.Join(errMalformedChunkedBody, err)
	default:
		return err
	}
}

// bodySource preserves the actual wire read failure when a streaming decoder
// replaces it with its own truncated-frame error.
type bodySource struct {
	io.Reader
	total   int
	err     error
	chunked bool
}

func (r *bodySource) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	err = chunkedBodyError(r.chunked, err)
	r.total += n
	if r.total > maxRequestBodySize {
		err = ErrRequestBodyTooLarge
	}
	if r.err == nil && err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

func (r *bodySource) decodeError(err error) error {
	if r.err != nil {
		return errors.Join(bodyError(RequestBodyRead, r.err), bodyError(RequestBodyDecode, err))
	}
	return bodyError(RequestBodyDecode, err)
}
