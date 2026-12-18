package videoread

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const (
	backend        = "https://chatgpt.com/backend-api"
	filesURL       = backend + "/files"
	mcpURL         = backend + "/ps/mcp"
	MaxFramesBytes = 16 << 20
)

var fileID = regexp.MustCompile(`^file[-_][a-zA-Z0-9_-]{1,128}$`)

type Remote struct {
	client                 *http.Client
	headers                http.Header
	session, protocol, ref string
	sequence               int
}

func NewRemote(client *http.Client, headers http.Header) *Remote {
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	auth := http.Header{}
	for _, key := range []string{"Authorization", "ChatGPT-Account-ID", "User-Agent"} {
		if v := headers.Get(key); v != "" {
			auth.Set(key, v)
		}
	}
	return &Remote{client: &c, headers: auth}
}

// 不把临时地址、上游正文或认证头放入错误。
func (r *Remote) send(ctx context.Context, method, target string, body []byte, headers http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid video service request")
	}
	req.Header = headers
	resp, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("video service transport failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, fmt.Errorf("video service returned HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func (r *Remote) post(ctx context.Context, target string, payload any, id int) (gjson.Result, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return gjson.Result{}, err
	}
	headers := r.headers.Clone()
	headers.Set("Content-Type", "application/json")
	if target == mcpURL {
		headers.Set("Accept", "application/json, text/event-stream")
		headers.Set("X-OpenAI-Product-Sku", "codex")
		headers.Set("Originator", "codex_cli_rs")
		if r.session != "" {
			headers.Set("Mcp-Session-Id", r.session)
		}
		if r.protocol != "" {
			headers.Set("MCP-Protocol-Version", r.protocol)
		}
	}
	resp, err := r.send(ctx, "POST", target, body, headers)
	if err != nil {
		return gjson.Result{}, err
	}
	defer resp.Body.Close()
	if target == mcpURL {
		if id == 0 {
			r.session = resp.Header.Get("Mcp-Session-Id")
		}
		if id < 0 {
			return gjson.Result{}, nil
		}
	}
	limit := int64(1 << 20)
	if id > 0 {
		limit += MaxFramesBytes
	}
	reader := io.LimitReader(resp.Body, limit+1)
	if target == mcpURL && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return readMCPStream(reader, id)
	}
	data, err := io.ReadAll(reader)
	if err != nil || int64(len(data)) > limit || !gjson.ValidBytes(data) {
		return gjson.Result{}, errors.New("invalid video service response")
	}
	result := gjson.ParseBytes(data)
	if target != mcpURL {
		return result, nil
	}
	return rpcResult(result, id)
}

func rpcResult(msg gjson.Result, id int) (gjson.Result, error) {
	result := msg.Get("result")
	if msg.Get("id").String() != fmt.Sprint(id) || msg.Get("error").Exists() || !result.IsObject() || result.Get("isError").Bool() {
		return gjson.Result{}, errors.New("video tool call failed")
	}
	return result, nil
}

func readMCPStream(src io.Reader, id int) (gjson.Result, error) {
	scan := bufio.NewScanner(src)
	scan.Buffer(nil, MaxFramesBytes+(1<<20))
	var data strings.Builder
	for scan.Scan() {
		line := scan.Text()
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			data.WriteString(strings.TrimSpace(value))
			data.WriteByte('\n')
		}
		if line == "" && data.Len() > 0 {
			if !gjson.Valid(data.String()) {
				return gjson.Result{}, errors.New("invalid video event")
			}
			msg := gjson.Parse(data.String())
			if msg.Get("id").String() == fmt.Sprint(id) {
				return rpcResult(msg, id)
			}
			data.Reset()
		}
	}
	return gjson.Result{}, errors.New("video tool stream ended without a result")
}

func (r *Remote) Upload(ctx context.Context, data []byte, model string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	create := map[string]any{"file_name": "video.mp4", "file_size": len(data), "use_case": "codex", "codex_connector_id": "connector_openai_video_tool", "codex_action_name": "video_view", "codex_model": model}
	result, err := r.post(ctx, filesURL, create, -1)
	if err != nil {
		return err
	}
	id := result.Get("file_id").Str
	target, err := url.Parse(result.Get("upload_url").Str)
	if !fileID.MatchString(id) || err != nil || target.Scheme != "https" || target.User != nil || target.Port() != "" || target.Fragment != "" || !trustedBlob(target.Hostname()) {
		return errors.New("invalid video upload destination")
	}
	headers := http.Header{"Content-Type": {"video/mp4"}, "X-Ms-Blob-Type": {"BlockBlob"}}
	result.Get("upload_headers").ForEach(func(k, v gjson.Result) bool {
		if strings.HasPrefix(strings.ToLower(k.Str), "x-ms-") || strings.EqualFold(k.Str, "Content-Type") {
			headers.Set(k.Str, v.Str)
		}
		return true
	})
	resp, err := r.send(ctx, "PUT", target.String(), data, headers)
	if err != nil {
		return err
	}
	resp.Body.Close()
	finalize := map[string]any{}
	if result.Get("pdf_c2pa_reservation").Bool() {
		finalize["pdf_c2pa_create_request"] = create
	}
	for {
		status, err := r.post(ctx, filesURL+"/"+id+"/uploaded", finalize, -1)
		if err != nil {
			return err
		}
		switch status.Get("status").Str {
		case "success":
			if status.Get("download_url").Str == "" {
				return errors.New("video file is not ready")
			}
			r.ref = "sediment://" + id
			return nil
		case "retry":
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		default:
			return errors.New("video upload finalization failed")
		}
	}
}

func trustedBlob(host string) bool {
	host = strings.ToLower(host)
	if !strings.HasSuffix(host, ".blob.core.windows.net") && !strings.HasSuffix(host, ".oaiusercontent.com") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func (r *Remote) Frames(ctx context.Context, segment Segment, remaining int) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if r.protocol == "" {
		init, err := r.post(ctx, mcpURL, map[string]any{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "codex-mcp-client", "version": "0.177.4"}}}, 0)
		if err != nil {
			return nil, err
		}
		r.protocol = init.Get("protocolVersion").Str
		if r.protocol == "" {
			return nil, errors.New("video service protocol missing")
		}
		if _, err = r.post(ctx, mcpURL, map[string]string{"jsonrpc": "2.0", "method": "notifications/initialized"}, -1); err != nil {
			return nil, err
		}
	}
	r.sequence++
	args := map[string]any{"source_ref": r.ref, "start": segment.Start, "end": segment.End, "fps": segment.FPS}
	meta := map[string]any{"resource_uri": "/connector_openai_video_tool/implicit_link::connector_openai_video_tool/video_view", "contains_mcp_source": true, "call_id": "call_" + uuid.NewString()}
	params := map[string]any{"name": "video_understanding.video_view", "arguments": args, "_meta": map[string]any{"_codex_apps": meta}}
	result, err := r.post(ctx, mcpURL, map[string]any{"jsonrpc": "2.0", "id": r.sequence, "method": "tools/call", "params": params}, r.sequence)
	if err != nil {
		return nil, err
	}
	var frames []string
	for _, block := range result.Get("content").Array() {
		if block.Get("type").Str == "text" {
			continue
		}
		mime, data := block.Get("mimeType").Str, block.Get("data").Str
		prefix := "data:" + mime + ";base64,"
		remaining -= len(prefix) + len(data)
		if block.Get("type").Str != "image" || mime != "image/png" && mime != "image/jpeg" || remaining < 0 || len(frames) >= 12 || data == "" {
			return nil, errors.New("invalid or oversized video frames")
		}
		if !validFrame(mime, data) {
			return nil, errors.New("invalid frame encoding")
		}
		frames = append(frames, prefix+data)
	}
	if len(frames) == 0 {
		return nil, errors.New("video read returned no frames")
	}
	return frames, nil
}

func validFrame(mime, data string) bool {
	src := base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(data))
	decode := png.DecodeConfig
	if mime == "image/jpeg" {
		decode = jpeg.DecodeConfig
	}
	cfg, err := decode(src)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return false
	}
	_, err = io.Copy(io.Discard, src)
	return err == nil
}

func (r *Remote) Close(ctx context.Context) error {
	if r.session == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	h := r.headers.Clone()
	h.Set("Mcp-Session-Id", r.session)
	h.Set("Mcp-Protocol-Version", r.protocol)
	resp, err := r.send(ctx, "DELETE", mcpURL, nil, h)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}
