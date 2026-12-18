package videoread

import (
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	MaxFile  = 32 << 20
	Lifetime = 15 * time.Minute
	Prefix   = "file-axon-video-"
)

var (
	ErrFull    = errors.New("video storage busy")
	ErrLimit   = errors.New("video upload quota exceeded")
	ErrMissing = errors.New("file not found")
	ErrSize    = errors.New("MP4 exceeds 32 MiB")
	ErrFormat  = errors.New("expected a complete MP4 with a video track")
)

type Owner struct{ Project, User, Key int }

// Grant 只保存上游文件的摘要和绑定来源，不把文件名或内容写入配置。
type Grant struct {
	Project  int    `conf:"project" yaml:"project" json:"project"`
	User     int    `conf:"user" yaml:"user" json:"user"`
	Key      int    `conf:"key_id" yaml:"key_id" json:"key_id"`
	Channel  int    `conf:"channel" yaml:"channel" json:"channel"`
	KeyRef   string `conf:"key_ref" yaml:"key_ref" json:"key_ref"`
	Upstream string `conf:"upstream_ref" yaml:"upstream_ref" json:"upstream_ref"`
	Digest   string `conf:"file_sha256" yaml:"file_sha256" json:"file_sha256"`
}
type File struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Purpose string `json:"purpose"`
	Name    string `json:"filename"`
	Size    int    `json:"bytes"`
	Created int64  `json:"created_at"`
}
type entry struct {
	owner   Owner
	data    []byte
	expires time.Time
	timer   *time.Timer
	readers int
	removed bool
}
type quota struct{ bytes, count int }
type Store struct {
	mu               sync.Mutex
	files            map[string]*entry
	owners           map[Owner]quota
	total            quota
	reading, working int
	stopped          bool
}

func NewStore() *Store {
	return &Store{files: make(map[string]*entry), owners: make(map[Owner]quota)}
}

func (s *Store) charge(o Owner, bytes, count int) {
	q := s.owners[o]
	q.bytes += bytes
	q.count += count
	s.total.bytes += bytes
	s.total.count += count
	if q.count == 0 {
		delete(s.owners, o)
	} else {
		s.owners[o] = q
	}
}

func (s *Store) Put(o Owner, name string, r io.Reader) (File, error) {
	s.mu.Lock()
	q := s.owners[o]
	switch {
	case s.stopped || s.total.count >= 1024:
		s.mu.Unlock()
		return File{}, ErrFull
	case q.count >= 64:
		s.mu.Unlock()
		return File{}, ErrLimit
	}
	s.charge(o, 0, 1)
	s.mu.Unlock()
	// 分段预占包含在途上传，避免小文件也占满 32 MiB。
	var data []byte
	committed := false
	defer func() {
		if !committed {
			s.mu.Lock()
			s.charge(o, -cap(data), -1)
			s.mu.Unlock()
		}
	}()
	for {
		// 先确认还有字节再扩容，刚好填满缓冲区的文件无需再申请一倍配额。
		var first [1]byte
		if _, err := io.ReadFull(r, first[:]); err == io.EOF {
			break
		} else if err != nil {
			return File{}, err
		}
		if len(data) == MaxFile {
			return File{}, ErrSize
		}
		s.mu.Lock()
		available := min(128<<20-s.total.bytes, 64<<20-s.owners[o].bytes)
		if s.stopped || s.total.bytes >= 128<<20 {
			s.mu.Unlock()
			return File{}, ErrFull
		}
		if available <= 0 {
			s.mu.Unlock()
			return File{}, ErrLimit
		}
		added := min(MaxFile-len(data), max(32<<10, len(data)), available)
		s.charge(o, added, 0)
		s.mu.Unlock()
		grown := make([]byte, len(data)+1, len(data)+added)
		copy(grown, data)
		grown[len(data)] = first[0]
		data = grown
		n, err := io.ReadFull(r, data[len(data):cap(data)])
		data = data[:len(data)+n]
		if err == io.ErrUnexpectedEOF || err == io.EOF {
			break
		}
		if err != nil {
			return File{}, err
		}
	}
	if !validMP4(data) {
		return File{}, ErrFormat
	}
	exact := data
	if len(data) < cap(data) {
		exact = make([]byte, len(data))
		copy(exact, data)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return File{}, ErrFull
	}
	s.charge(o, len(data)-cap(data), 0)
	data = exact
	now := time.Now()
	file := File{ID: Prefix + uuid.NewString(), Name: name, Size: len(data), Object: "file", Purpose: "user_data", Created: now.Unix()}
	e := &entry{owner: o, data: data, expires: now.Add(Lifetime)}
	s.files[file.ID] = e
	e.timer = time.AfterFunc(Lifetime, func() { s.Delete(o, file.ID) })
	committed = true
	return file, nil
}

func (s *Store) remove(id string, e *entry) {
	delete(s.files, id)
	e.timer.Stop()
	e.removed = true
	if e.readers == 0 {
		s.charge(e.owner, -cap(e.data), -1)
		e.data = nil
	}
}

func (s *Store) Delete(o Owner, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.files[id]
	if e == nil || e.owner != o {
		return false
	}
	s.remove(id, e)
	return time.Now().Before(e.expires)
}

func (s *Store) Acquire(o Owner, id string) ([]byte, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.files[id]
	if e == nil || e.owner != o || !time.Now().Before(e.expires) {
		return nil, nil, ErrMissing
	}
	// 每次读取最多保留一份 16 MiB 的编码帧历史。原始 MP4 由所有读取共享。
	if s.reading >= 8 || s.working+MaxFramesBytes > 128<<20 {
		return nil, nil, ErrFull
	}
	e.readers++
	s.reading++
	s.working += MaxFramesBytes
	return e.data, sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		e.readers--
		s.reading--
		s.working -= MaxFramesBytes
		if e.removed && e.readers == 0 {
			s.charge(o, -cap(e.data), -1)
			e.data = nil
		}
	}), nil
}

func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	for id, e := range s.files {
		s.remove(id, e)
	}
}

func validMP4(data []byte) bool {
	var mp4, video, media bool
	ok := boxes(data, func(kind string, b []byte) bool {
		switch kind {
		case "ftyp":
			if len(b) < 8 || len(b)%4 != 0 {
				return false
			}
			for i := 0; i < len(b); i += 4 {
				if i == 4 {
					continue
				}
				switch string(b[i : i+4]) {
				case "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "mp41", "mp42", "avc1", "M4V ", "dash":
					mp4 = true
				}
			}
		case "mdat":
			media = media || len(b) > 0
		case "moov":
			return boxes(b, func(k string, track []byte) bool {
				if k != "trak" {
					return true
				}
				return boxes(track, func(k string, mdia []byte) bool {
					if k != "mdia" {
						return true
					}
					return boxes(mdia, func(k string, handler []byte) bool {
						if k == "hdlr" && len(handler) >= 24 && string(handler[8:12]) == "vide" {
							video = true
						}
						return true
					})
				})
			})
		}
		return true
	})
	return ok && mp4 && video && media
}

func boxes(data []byte, visit func(string, []byte) bool) bool {
	for len(data) != 0 {
		if len(data) < 8 {
			return false
		}
		size := uint64(binary.BigEndian.Uint32(data))
		header := uint64(8)
		switch size {
		case 0:
			size = uint64(len(data))
		case 1:
			if len(data) < 16 {
				return false
			}
			size = binary.BigEndian.Uint64(data[8:])
			header = 16
		}
		if size < header || size > uint64(len(data)) || !visit(string(data[4:8]), data[header:size]) {
			return false
		}
		data = data[size:]
	}
	return true
}
