package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	errNoRetry    = errors.New("no retry")
	errCacheRetry = errors.New("cache retry")
)

type cacheMeta struct {
	URL         string    `json:"url"`
	Filename    string    `json:"filename"`
	ContentType string    `json:"content_type"`
	Size        int64     `json:"size"`
	Complete    bool      `json:"complete"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type cacheTask struct {
	key     string
	url     string
	headers reqHeaders

	mu      sync.Mutex
	started bool
	done    bool
	err     error
	written int64
	total   int64
	meta    cacheMeta
	notify  chan struct{}
}

func (t *cacheTask) wake() {
	t.mu.Lock()
	close(t.notify)
	t.notify = make(chan struct{})
	t.mu.Unlock()
}

// cacheStore keeps downloaded files on disk (opt-in via RELAY_CACHE_DIR).
// One background download per URL; HTTP responses follow the file as it grows.
type cacheStore struct {
	dir     string
	ttl     time.Duration
	maxSize int64
	client  *http.Client
	cfg     *config

	mu    sync.Mutex
	tasks map[string]*cacheTask
}

func newCacheStore(cfg config, client *http.Client) *cacheStore {
	return &cacheStore{
		dir:     cfg.cacheDir,
		ttl:     time.Duration(cfg.cacheTTLMin) * time.Minute,
		maxSize: cfg.cacheMaxMB * 1024 * 1024,
		client:  client,
		cfg:     &cfg,
		tasks:   map[string]*cacheTask{},
	}
}

func cacheKey(rawurl string, h reqHeaders) string {
	sum := sha256.Sum256([]byte(rawurl + "\x00" + h.Referer + "\x00" + h.Cookie + "\x00" + h.UA))
	return hex.EncodeToString(sum[:16])
}

func (c *cacheStore) dataPath(key string) string { return filepath.Join(c.dir, key+".bin") }
func (c *cacheStore) metaPath(key string) string { return filepath.Join(c.dir, key+".json") }

func (c *cacheStore) saveMeta(key string, m cacheMeta) {
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	_ = os.WriteFile(c.metaPath(key), b, 0o600)
}

func (c *cacheStore) getOrCreate(target *url.URL, h reqHeaders) *cacheTask {
	rawurl := target.String()
	key := cacheKey(rawurl, h)
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.tasks[key]; ok {
		t.mu.Lock()
		failed := t.done && t.err != nil
		t.mu.Unlock()
		if !failed {
			return t
		}
		delete(c.tasks, key)
	}

	t := &cacheTask{
		key:     key,
		url:     rawurl,
		headers: h,
		total:   -1,
		notify:  make(chan struct{}),
		meta: cacheMeta{
			URL:         rawurl,
			Filename:    filenameFromURL(target),
			ContentType: "application/octet-stream",
		},
	}
	if b, err := os.ReadFile(c.metaPath(key)); err == nil {
		var m cacheMeta
		if json.Unmarshal(b, &m) == nil && m.URL == rawurl {
			if m.Filename != "" {
				t.meta.Filename = m.Filename
			}
			if m.ContentType != "" {
				t.meta.ContentType = m.ContentType
			}
			t.meta.Size = m.Size
			t.total = m.Size
			if fi, err := os.Stat(c.dataPath(key)); err == nil {
				t.written = fi.Size()
			}
			if m.Complete && m.Size >= 0 && t.written == m.Size {
				t.started = true
				t.done = true
				t.meta.Complete = true
			}
		}
	}
	c.tasks[key] = t
	if !t.done {
		go c.download(t)
	}
	return t
}

func (c *cacheStore) download(t *cacheTask) {
	f, err := os.OpenFile(c.dataPath(t.key), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		c.finish(t, err)
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		c.finish(t, err)
		return
	}
	offset := fi.Size()
	if t.total >= 0 && offset > t.total {
		_ = f.Truncate(0)
		offset = 0
	}
	t.mu.Lock()
	t.written = offset
	t.mu.Unlock()

	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		if err := c.fetchInto(t, f, &offset); err == nil {
			t.mu.Lock()
			t.meta.Complete = true
			t.meta.Size = offset
			t.meta.UpdatedAt = time.Now()
			t.total = offset
			t.written = offset
			t.done = true
			t.started = true
			meta := t.meta
			t.mu.Unlock()
			c.saveMeta(t.key, meta)
			t.wake()
			return
		} else {
			lastErr = err
			if errors.Is(err, errNoRetry) {
				break
			}
		}
	}
	c.finish(t, lastErr)
}

func (c *cacheStore) finish(t *cacheTask, err error) {
	if err == nil {
		err = errors.New("下载失败")
	}
	t.mu.Lock()
	t.err = err
	t.done = true
	t.mu.Unlock()
	t.wake()
}

func (c *cacheStore) fetchInto(t *cacheTask, f *os.File, offset *int64) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, t.url, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", errNoRetry, err)
	}
	t.headers.apply(req, c.cfg.userAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	if *offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", *offset))
	}
	resp, err := c.client.Do(req)
	if err != nil {
		if errors.Is(err, errBlockedTarget) {
			return fmt.Errorf("%w: %v", errNoRetry, err)
		}
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		if err := f.Truncate(0); err != nil {
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		*offset = 0
		t.mu.Lock()
		t.written = 0
		t.total = resp.ContentLength
		t.meta.Filename = filenameFromResponse(resp)
		t.meta.ContentType = resp.Header.Get("Content-Type")
		if t.meta.ContentType == "" {
			t.meta.ContentType = "application/octet-stream"
		}
		t.meta.Size = resp.ContentLength
		t.meta.UpdatedAt = time.Now()
		t.started = true
		t.mu.Unlock()
		t.wake()
	case http.StatusPartialContent:
		total := parseContentRangeTotal(resp.Header.Get("Content-Range"))
		t.mu.Lock()
		if total >= 0 {
			t.total = total
			t.meta.Size = total
		}
		if cd := resp.Header.Get("Content-Disposition"); cd != "" {
			t.meta.Filename = filenameFromResponse(resp)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			t.meta.ContentType = ct
		}
		t.started = true
		t.mu.Unlock()
		t.wake()
	case http.StatusRequestedRangeNotSatisfiable:
		total := parseContentRangeTotal(resp.Header.Get("Content-Range"))
		if total >= 0 && total == *offset {
			return nil
		}
		_ = f.Truncate(0)
		_, _ = f.Seek(0, io.SeekStart)
		*offset = 0
		t.mu.Lock()
		t.written = 0
		t.mu.Unlock()
		t.wake()
		return errCacheRetry
	default:
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return fmt.Errorf("%w: 目标站点返回 HTTP %d", errNoRetry, resp.StatusCode)
		}
		return fmt.Errorf("目标站点返回 HTTP %d", resp.StatusCode)
	}

	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.WriteAt(buf[:n], *offset); werr != nil {
				return werr
			}
			*offset += int64(n)
			t.mu.Lock()
			t.written = *offset
			t.mu.Unlock()
			t.wake()
		}
		if rerr == io.EOF {
			if t.total >= 0 && *offset < t.total {
				return errors.New("传输提前结束")
			}
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// serve follows the cache task and streams bytes to the client.
func (c *cacheStore) serve(w http.ResponseWriter, r *http.Request, s *server, target *url.URL, hdrs reqHeaders, job string) {
	t := c.getOrCreate(target, hdrs)

	for {
		t.mu.Lock()
		started, done, terr, ch := t.started, t.done, t.err, t.notify
		t.mu.Unlock()
		if started || done {
			if done && terr != nil && !started {
				http.Error(w, "无法连接目标站点: "+shortErr(terr), http.StatusBadGateway)
				return
			}
			break
		}
		select {
		case <-ch:
		case <-r.Context().Done():
			return
		}
	}

	t.mu.Lock()
	meta := t.meta
	total := t.total
	t.mu.Unlock()

	if err := s.usage.check(total); err != nil {
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	}

	name := meta.Filename
	if name == "" {
		name = "download.bin"
	}
	th := s.history.begin(job, name, target.String(), r.Header.Get("Range"), total)
	status, errMsg := "done", ""
	defer func() { th.end(status, errMsg) }()

	h := w.Header()
	ct := meta.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	h.Set("Content-Type", ct)
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	h.Set("Accept-Ranges", "bytes")
	h.Set("X-Accel-Buffering", "no")
	h.Set("Cache-Control", "no-store")

	start, end := int64(0), int64(-1)
	partial := false
	if total >= 0 {
		end = total - 1
	}
	if rng := r.Header.Get("Range"); rng != "" && total >= 0 {
		if s0, e0, ok := parseRange(rng, total); ok {
			start, end = s0, e0
			partial = true
		}
	}
	remaining := int64(-1)
	if total >= 0 {
		remaining = end - start + 1
		if partial {
			h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
			h.Set("Content-Length", strconv.FormatInt(remaining, 10))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			h.Set("Content-Length", strconv.FormatInt(total, 10))
			w.WriteHeader(http.StatusOK)
		}
	} else {
		w.WriteHeader(http.StatusOK)
	}

	f, err := os.Open(c.dataPath(t.key))
	if err != nil {
		status, errMsg = "failed", "缓存文件不可用"
		return
	}
	defer f.Close()

	rc := http.NewResponseController(w)
	local := newBucket(float64(s.cfg.speedLimitKbps) * 1024)
	buf := make([]byte, 32*1024)
	pos := start

	for {
		t.mu.Lock()
		written, done, terr, ch := t.written, t.done, t.err, t.notify
		t.mu.Unlock()

		avail := written - pos
		if avail > 0 {
			if remaining >= 0 && avail > remaining {
				avail = remaining
			}
			if avail > int64(len(buf)) {
				avail = int64(len(buf))
			}
			n, rerr := f.ReadAt(buf[:avail], pos)
			if n > 0 {
				if err := s.limiter.wait(r.Context(), n); err != nil {
					status = "cancelled"
					return
				}
				if err := local.wait(r.Context(), n); err != nil {
					status = "cancelled"
					return
				}
				if _, werr := w.Write(buf[:n]); werr != nil {
					status = "cancelled"
					return
				}
				_ = rc.Flush()
				pos += int64(n)
				if remaining >= 0 {
					remaining -= int64(n)
					if remaining == 0 {
						return
					}
				}
				s.usage.add(int64(n))
				th.addBytes(int64(n))
				if s.usage.overQuota() {
					status, errMsg = "failed", "流量配额已用完，传输中断"
					return
				}
			}
			if rerr != nil && rerr != io.EOF {
				status, errMsg = "failed", "读取缓存失败"
				return
			}
			continue
		}
		if done {
			if terr != nil {
				status, errMsg = "failed", "目标下载中断: "+shortErr(terr)
			}
			return
		}
		select {
		case <-ch:
		case <-r.Context().Done():
			status = "cancelled"
			return
		}
	}
}

func (c *cacheStore) cleanupLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.cleanup()
		}
	}
}

func (c *cacheStore) cleanup() {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	now := time.Now()
	type item struct {
		key  string
		path string
		size int64
		mod  time.Time
	}
	var items []item
	var total int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".bin") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		key := strings.TrimSuffix(e.Name(), ".bin")
		c.mu.Lock()
		t := c.tasks[key]
		c.mu.Unlock()
		if t != nil {
			t.mu.Lock()
			active := !t.done
			t.mu.Unlock()
			if active {
				total += fi.Size()
				continue
			}
		}
		if c.ttl > 0 && now.Sub(fi.ModTime()) > c.ttl {
			c.remove(key)
			continue
		}
		items = append(items, item{key: key, path: filepath.Join(c.dir, e.Name()), size: fi.Size(), mod: fi.ModTime()})
		total += fi.Size()
	}
	if c.maxSize > 0 && total > c.maxSize {
		sort.Slice(items, func(i, j int) bool { return items[i].mod.Before(items[j].mod) })
		for _, it := range items {
			if total <= c.maxSize {
				break
			}
			c.remove(it.key)
			total -= it.size
		}
	}
}

func (c *cacheStore) remove(key string) {
	_ = os.Remove(c.dataPath(key))
	_ = os.Remove(c.metaPath(key))
	c.mu.Lock()
	if t, ok := c.tasks[key]; ok {
		t.mu.Lock()
		done := t.done
		t.mu.Unlock()
		if done {
			delete(c.tasks, key)
		}
	}
	c.mu.Unlock()
}

func parseRange(v string, size int64) (int64, int64, bool) {
	v = strings.TrimSpace(v)
	if len(v) < 6 || !strings.EqualFold(v[:6], "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(v[6:])
	if strings.Contains(spec, ",") {
		spec = strings.SplitN(spec, ",", 2)[0]
	}
	i := strings.Index(spec, "-")
	if i < 0 {
		return 0, 0, false
	}
	a, b := strings.TrimSpace(spec[:i]), strings.TrimSpace(spec[i+1:])
	var start, end int64
	if a == "" {
		if b == "" {
			return 0, 0, false
		}
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		start, end = size-n, size-1
	} else {
		n, err := strconv.ParseInt(a, 10, 64)
		if err != nil || n < 0 {
			return 0, 0, false
		}
		start = n
		if b == "" {
			end = size - 1
		} else {
			e, err := strconv.ParseInt(b, 10, 64)
			if err != nil {
				return 0, 0, false
			}
			end = e
			if end >= size {
				end = size - 1
			}
		}
	}
	if start > end || start >= size {
		return 0, 0, false
	}
	return start, end, true
}
