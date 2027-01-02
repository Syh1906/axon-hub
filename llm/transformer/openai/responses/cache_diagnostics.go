package responses

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// Short or predictable client IDs must not be recoverable by hashing guesses
// against a database export. These tags are never used to select a route.
var cacheDiagnosticKey = func() [32]byte {
	var key [32]byte
	rand.Read(key[:])
	return key
}()

const cacheKeyTagLimit = 4096

// CacheDiagnosticScope identifies a caller only within this process.
func CacheDiagnosticScope(ctx context.Context) string {
	return cacheDiagnosticTag(ctx, "scope", []byte("responses"))
}

// CacheKeyTag compares decoded cache keys and handshake session IDs.
func CacheKeyTag(ctx context.Context, key string) string {
	if len(key) > cacheKeyTagLimit {
		return "unknown"
	}
	return cacheDiagnosticTag(ctx, "key", []byte(key))
}

// cacheDiagnosticTag is comparable only within the same process and caller.
func cacheDiagnosticTag(ctx context.Context, kind string, value []byte) string {
	if len(value) == 0 {
		return ""
	}
	scope, _ := shared.GetSessionScope(ctx)
	if scope == "" {
		return ""
	}
	h := hmac.New(sha256.New, cacheDiagnosticKey[:])
	h.Write([]byte(scope))
	h.Write([]byte{0})
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write(value)
	var sum [32]byte
	return hex.EncodeToString(h.Sum(sum[:0])[:12])
}

func rawCacheKeyTag(ctx context.Context, raw []byte) string {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	// A single byte can occupy six bytes in a JSON Unicode escape.
	if len(raw) > 6*cacheKeyTagLimit+2 || raw[0] != '"' {
		return "unknown"
	}
	return CacheKeyTag(ctx, gjson.ParseBytes(raw).Str)
}

// HTTPResponseCacheTags skips input in place, including multi-megabyte images.
// A repeated top-level field has no unambiguous value for a third-party peer.
func HTTPResponseCacheTags(ctx context.Context, body []byte) (key, tools string) {
	dec := jsontext.NewDecoder(bytes.NewBuffer(body), jsontext.AllowDuplicateNames(true))
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return "unknown", "unknown"
	}
	var seenKey, seenTools bool
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return "unknown", "unknown"
		}
		field := name.String()
		if field != "prompt_cache_key" && field != "tools" {
			if dec.SkipValue() != nil {
				return "unknown", "unknown"
			}
			continue
		}
		value, err := dec.ReadValue()
		if err != nil {
			return "unknown", "unknown"
		}
		if field == "prompt_cache_key" {
			if seenKey {
				key = "unknown"
			} else {
				key = rawCacheKeyTag(ctx, value)
				seenKey = true
			}
		} else if seenTools {
			tools = "unknown"
		} else {
			tools = cacheDiagnosticTag(ctx, "tools", value)
			seenTools = true
		}
	}
	return key, tools
}

func recordCacheHandshake(ctx context.Context, timing *httpclient.WebSocketTimings, pc *pooledWebSocketConn, headers http.Header, payload webSocketCreatePayload) {
	timing.CacheKeyTag = rawCacheKeyTag(ctx, payload["prompt_cache_key"])
	timing.ToolsTag = cacheDiagnosticTag(ctx, "tools", payload["tools"])
	if pc != nil {
		timing.SessionTag = pc.sessionTag
	} else {
		timing.SessionTag = handshakeSessionTag(ctx, headers)
	}
}

func handshakeSessionTag(ctx context.Context, headers http.Header) string {
	var session string
	for name, values := range headers {
		switch http.CanonicalHeaderKey(name) {
		case webSocketSessionHeader, "Session-Id", "X-Session-Id":
		default:
			continue
		}
		for _, value := range values {
			value = strings.Trim(value, " \t")
			if value == "" {
				continue
			}
			if session != "" && value != session {
				return "conflict"
			}
			session = value
		}
	}
	return CacheKeyTag(ctx, session)
}
