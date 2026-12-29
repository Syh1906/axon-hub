package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestResponseWriteTimeoutKeepsDeliveryWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config Config
		want   time.Duration
	}{
		{"request", Config{RequestTimeout: 2 * time.Second, LLMRequestTimeout: time.Second}, 32 * time.Second},
		{"inference", Config{RequestTimeout: time.Second, LLMRequestTimeout: 3 * time.Second}, 33 * time.Second},
		{"probe", Config{ChannelTestTimeout: 4 * time.Second}, 34 * time.Second},
		{"disabled", Config{}, 0},
		{"negative", Config{RequestTimeout: -time.Second, LLMRequestTimeout: -time.Second, ChannelTestTimeout: -time.Second}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.want, responseWriteTimeout(tc.config)) })
	}
}
