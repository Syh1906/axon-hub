package middleware

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/looplj/axonhub/internal/log"
)

const InferenceDeliveryWindow = 30 * time.Second

// WithInferenceDeadline interrupts receiving when the existing request budget
// expires. It does not replace an earlier server ReadTimeout or touch upgraded
// WebSocket connections. File and management routes do not install it.
func WithInferenceDeadline() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodGet && websocket.IsWebSocketUpgrade(c.Request) {
			c.Next()
			return
		}
		ctx := c.Request.Context()
		controller := http.NewResponseController(c.Writer)
		if deadline, ok := ctx.Deadline(); ok {
			if err := controller.SetWriteDeadline(deadline.Add(InferenceDeliveryWindow)); err != nil && !errors.Is(err, http.ErrNotSupported) {
				log.Error(ctx, "could not set inference response write deadline", log.Cause(err))
			}
		}
		if (c.Request.Method != http.MethodPost && c.Request.Method != http.MethodDelete) || c.Request.Body == nil || c.Request.Body == http.NoBody || ctx.Done() == nil {
			c.Next()
			return
		}
		callbackDone := make(chan struct{})
		var interruptErr error
		stop := context.AfterFunc(ctx, func() {
			defer close(callbackDone)
			defer func() {
				if cause := recover(); cause != nil {
					log.Error(ctx, "panic interrupting inference request body", log.Any("panic", cause))
				}
			}()
			// Setting a future absolute deadline here would extend a shorter
			// server deadline. Only interrupt once this request is canceled.
			interruptErr = controller.SetReadDeadline(time.Now())
			if errors.Is(interruptErr, http.ErrNotSupported) {
				interruptErr = nil
			}
		})
		originalBody := c.Request.Body
		// HTTP/2 may deliver all declared bytes before END_STREAM or trailers.
		remaining := int64(-1)
		if c.Request.ProtoMajor == 1 {
			remaining = c.Request.ContentLength
		}
		body := &inferenceDeadlineBody{ReadCloser: originalBody, remaining: remaining, abortUnread: func() error {
			if c.Request.ProtoMajor != 1 {
				return originalBody.Close()
			}
			c.Header("Connection", "close")
			// Close drains small unread HTTP/1 bodies. Expire reads first even
			// for an early 409/413, not just after a network read has failed.
			err := controller.SetReadDeadline(time.Now())
			if err != nil {
				return err
			}
			closeErr := originalBody.Close()
			clearErr := controller.SetReadDeadline(time.Time{})
			return errors.Join(closeErr, clearErr)
		}, clear: func() error {
			if !stop() {
				<-callbackDone
			}
			// Join before clearing: a late callback must never expire the next
			// keep-alive request or a read during upstream execution.
			err := controller.SetReadDeadline(time.Time{})
			if errors.Is(err, http.ErrNotSupported) {
				err = nil
			}
			err = errors.Join(interruptErr, err)
			if err != nil {
				log.Error(ctx, "could not finish inference request read deadline", log.Cause(err))
			}
			return err
		}}
		c.Request.Body = body
		finish := func() {
			if err := body.finish(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				log.Debug(ctx, "Closed unread inference request body", log.Cause(err))
			}
		}
		c.Writer = &inferenceDeadlineWriter{ResponseWriter: c.Writer, beforeWrite: body.finish}
		defer finish()
		c.Next()
	}
}

type inferenceDeadlineBody struct {
	io.ReadCloser
	remaining   int64
	complete    bool
	closeErr    error
	clear       func() error
	abortUnread func() error
	once        sync.Once
	stopOnce    sync.Once
}

func (r *inferenceDeadlineBody) stopReading() {
	r.stopOnce.Do(func() { _ = r.clear() })
}

func (r *inferenceDeadlineBody) finish() error {
	r.stopReading()
	r.once.Do(func() {
		if !r.complete {
			r.closeErr = r.abortUnread()
		}
	})
	return r.closeErr
}

func (r *inferenceDeadlineBody) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if r.remaining >= 0 {
		r.remaining -= int64(n)
	}
	if err == io.EOF || r.remaining == 0 {
		r.complete = true
	}
	if err != nil || r.complete {
		// Do not close or join cleanup errors here: a Close can cancel the
		// server context and hide the original live-client format error.
		r.stopReading()
	}
	return n, err
}

func (r *inferenceDeadlineBody) Close() error {
	if !r.complete {
		return r.finish()
	}
	return errors.Join(r.ReadCloser.Close(), r.finish())
}

// Gin buffers WriteHeader. Guard all commit paths so net/http never starts
// draining an early-rejected upload before the body cleanup has bounded it.
type inferenceDeadlineWriter struct {
	gin.ResponseWriter
	beforeWrite func() error
}

func (w *inferenceDeadlineWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *inferenceDeadlineWriter) Flush() {
	_ = w.beforeWrite()
	w.ResponseWriter.Flush()
}

func (w *inferenceDeadlineWriter) WriteHeader(code int) {
	_ = w.beforeWrite()
	w.ResponseWriter.WriteHeader(code)
}

func (w *inferenceDeadlineWriter) WriteHeaderNow() {
	_ = w.beforeWrite()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *inferenceDeadlineWriter) Write(p []byte) (int, error) {
	_ = w.beforeWrite()
	return w.ResponseWriter.Write(p)
}

func (w *inferenceDeadlineWriter) WriteString(s string) (int, error) {
	_ = w.beforeWrite()
	return w.ResponseWriter.WriteString(s)
}
