package videoread

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"
)

func testMP4() []byte {
	box := func(kind string, content []byte) []byte {
		b := binary.BigEndian.AppendUint32(nil, uint32(len(content)+8))
		b = append(b, kind...)
		return append(b, content...)
	}
	h := make([]byte, 24)
	copy(h[8:], "vide")
	return bytes.Join([][]byte{box("ftyp", []byte("iso20000")), box("moov", box("trak", box("mdia", box("hdlr", h)))), box("mdat", []byte("sample"))}, nil)
}

func TestVideoReadExactUploadQuota(t *testing.T) {
	s := NewStore()
	defer s.Close()
	owner := Owner{1, 2, 3}
	for _, size := range []int{32 << 10, (32 << 10) + 1, (64 << 10) - 1} {
		b := testMP4()
		extra := make([]byte, size-len(b))
		binary.BigEndian.PutUint32(extra, uint32(len(extra)))
		copy(extra[4:8], "free")
		f, err := s.Put(owner, "clip.mp4", bytes.NewReader(append(b, extra...)))
		require.NoError(t, err)
		require.Equal(t, size, s.owners[owner].bytes)
		require.Equal(t, size, cap(s.files[f.ID].data))
		require.True(t, s.Delete(owner, f.ID))
		require.Zero(t, s.total.bytes)
	}
}

func TestVideoReadOwnership(t *testing.T) {
	s := NewStore()
	defer s.Close()
	owner := Owner{1, 2, 3}
	put := func() File {
		f, err := s.Put(owner, "test.mp4", bytes.NewReader(testMP4()))
		require.NoError(t, err)
		return f
	}
	id := put().ID
	for _, other := range []Owner{{2, 2, 3}, {1, 1, 3}, {1, 2, 4}} {
		_, _, err := s.Acquire(other, id)
		require.ErrorIs(t, err, ErrMissing)
		require.False(t, s.Delete(other, id))
	}
	other := NewStore()
	defer other.Close()
	_, _, err := other.Acquire(owner, id)
	require.ErrorIs(t, err, ErrMissing)
	data, release, err := s.Acquire(owner, id)
	require.NoError(t, err)
	var releases []func()
	for range 7 {
		_, free, err := s.Acquire(owner, id)
		require.NoError(t, err)
		releases = append(releases, free)
	}
	_, _, err = s.Acquire(owner, id)
	require.ErrorIs(t, err, ErrFull)
	for _, free := range releases {
		free()
	}
	require.True(t, s.Delete(owner, id))
	require.False(t, s.Delete(owner, id))
	_, _, err = s.Acquire(owner, id)
	require.ErrorIs(t, err, ErrMissing)
	require.Equal(t, testMP4(), data)
	require.Equal(t, 1, s.total.count)
	release()
	release()
	require.Zero(t, s.working)
	require.Equal(t, quota{}, s.total)
	id = put().ID
	s.files[id].expires = time.Now().Add(-time.Second)
	_, _, err = s.Acquire(owner, id)
	require.ErrorIs(t, err, ErrMissing)
	require.False(t, s.Delete(owner, id))
	require.Empty(t, s.owners)
	id = put().ID
	s.Close()
	_, _, err = s.Acquire(owner, id)
	require.ErrorIs(t, err, ErrMissing)
	require.Empty(t, s.owners)
}

func TestVideoReadUploadQuota(t *testing.T) {
	s := NewStore()
	defer s.Close()
	owner := Owner{1, 2, 3}
	b := testMP4()
	for _, bad := range [][]byte{b[:len(b)-1], bytes.Replace(b, []byte("vide"), []byte("soun"), 1), []byte("not a video")} {
		_, err := s.Put(owner, "test.mp4", bytes.NewReader(bad))
		require.ErrorIs(t, err, ErrFormat)
		require.Equal(t, quota{}, s.total)
	}
	_, err := s.Put(owner, "test.mp4", io.MultiReader(bytes.NewReader(b[:12]), iotest.ErrReader(context.Canceled)))
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, quota{}, s.total)
	var wg sync.WaitGroup
	results := make(chan error, 68)
	for range cap(results) {
		wg.Go(func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Errorf("concurrent upload panicked: %v", recovered)
				}
			}()
			_, err := s.Put(owner, "test.mp4", bytes.NewReader(b))
			results <- err
		})
	}
	wg.Wait()
	close(results)
	limited := 0
	for err := range results {
		if errors.Is(err, ErrLimit) {
			limited++
		} else {
			require.NoError(t, err)
		}
	}
	require.Equal(t, 4, limited)
	require.Equal(t, 64, s.total.count)
	s.Close()
	require.Empty(t, s.owners)
	require.Equal(t, quota{}, s.total)
}

func TestVideoReadRemoteValidation(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "test.blob.core.windows.net.evil.invalid", ".blob.core.windows.net", "evil..oaiusercontent.com"} {
		require.False(t, trustedBlob(host))
	}
	require.True(t, trustedBlob("a.blob.core.windows.net"))
	require.False(t, validFrame("image/png", "aW1hZ2U="))
	require.False(t, validFrame("image/jpeg", "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="))
	for _, body := range []string{"data: {}\n\n", "data: {\"id\":1,\"error\":{}}\n\n", "data: {\"id\":1,\"result\":{}}"} {
		_, err := readMCPStream(strings.NewReader(body), 1)
		require.Error(t, err)
	}
}

type mockTransport func(*http.Request) (*http.Response, error)

func (f mockTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVideoReadUploadStopsOnFailure(t *testing.T) {
	for _, mode := range []string{"invalid-target", "redirect", "interrupted", "cancel-ready"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls int
			client := &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody, Request: r}
				switch calls {
				case 1:
					target := "https://test.blob.core.windows.net/video?sig=private"
					if mode == "invalid-target" {
						target = "http://example.invalid"
					}
					resp.Body = io.NopCloser(strings.NewReader(`{"file_id":"file-test","upload_url":"` + target + `"}`))
				case 2:
					require.Empty(t, r.Header.Get("Authorization"))
					switch mode {
					case "redirect":
						resp.StatusCode = 307
						resp.Header.Set("Location", "https://example.invalid")
					case "interrupted":
						return nil, errors.New("private")
					}
				case 3:
					cancel()
					resp.Body = io.NopCloser(strings.NewReader(`{"status":"retry"}`))
				default:
					t.Fatal("unexpected upload replay")
				}
				return resp, nil
			})}
			remote := NewRemote(client, http.Header{"Authorization": {"synthetic"}})
			err := remote.Upload(ctx, testMP4(), "test")
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private")
			require.Equal(t, map[string]int{"invalid-target": 1, "redirect": 2, "interrupted": 2, "cancel-ready": 3}[mode], calls)
		})
	}
}
