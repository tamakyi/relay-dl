package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var forwardRespHeaders = []string{
	"Content-Type", "Content-Length", "Content-Range", "Content-Disposition",
	"Accept-Ranges", "Last-Modified", "ETag", "Content-Encoding", "Content-Language",
}

type probeResult struct {
	OK           bool   `json:"ok"`
	Error        string `json:"error,omitempty"`
	URL          string `json:"url,omitempty"`
	FinalURL     string `json:"final_url,omitempty"`
	Filename     string `json:"filename,omitempty"`
	Size         int64  `json:"size"`
	ContentType  string `json:"content_type,omitempty"`
	AcceptRanges bool   `json:"accept_ranges"`
	Status       int    `json:"status,omitempty"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) handleProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, probeResult{OK: false, Error: "method not allowed"})
		return
	}
	hdrs, err := headersFromRequest(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, probeResult{OK: false, Error: err.Error()})
		return
	}
	target, err := s.validateTarget(r.URL.Query().Get("url"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, probeResult{OK: false, Error: err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	resp, err := s.probeOnce(ctx, http.MethodHead, target, hdrs)
	if err != nil || resp == nil || resp.StatusCode >= 400 {
		if resp != nil {
			resp.Body.Close()
		}
		resp, err = s.probeOnce(ctx, http.MethodGet, target, hdrs)
	}
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, errBlockedTarget) {
			code = http.StatusForbidden
		}
		writeJSON(w, code, probeResult{OK: false, Error: "无法连接目标站点: " + shortErr(err)})
		return
	}
	defer resp.Body.Close()
	_, _ = io.CopyN(io.Discard, resp.Body, 8192)

	if resp.StatusCode >= 400 {
		writeJSON(w, http.StatusBadGateway, probeResult{OK: false, Error: fmt.Sprintf("目标站点返回 HTTP %d", resp.StatusCode)})
		return
	}

	res := probeResult{
		OK:           true,
		URL:          target.String(),
		FinalURL:     resp.Request.URL.String(),
		Filename:     filenameFromResponse(resp),
		Size:         -1,
		ContentType:  resp.Header.Get("Content-Type"),
		AcceptRanges: strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes") || resp.StatusCode == http.StatusPartialContent,
		Status:       resp.StatusCode,
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		if n, e := strconv.ParseInt(cl, 10, 64); e == nil && n >= 0 {
			res.Size = n
		}
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if n := parseContentRangeTotal(cr); n >= 0 {
			res.Size = n
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) probeOnce(ctx context.Context, method string, target *url.URL, hdrs reqHeaders) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.String(), nil)
	if err != nil {
		return nil, err
	}
	hdrs.apply(req, s.cfg.userAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	if method == http.MethodGet {
		req.Header.Set("Range", "bytes=0-0")
	}
	return s.client.Do(req)
}

func (s *server) handleFetch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var (
		rawURL string
		hdrs   reqHeaders
		job    string
	)
	if tk := r.URL.Query().Get("ticket"); tk != "" {
		t, ok := s.tickets.get(tk)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "下载票据无效或已过期"})
			return
		}
		rawURL = t.URL
		hdrs = reqHeaders{Referer: t.Referer, Cookie: t.Cookie, UA: t.UA}
	} else {
		if !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="relay-dl"`)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		rawURL = r.URL.Query().Get("url")
		var herr error
		hdrs, herr = headersFromRequest(r)
		if herr != nil {
			http.Error(w, herr.Error(), http.StatusBadRequest)
			return
		}
		job = strings.TrimSpace(r.Header.Get("X-Relay-Job"))
		if len(job) > 64 {
			job = job[:64]
		}
	}

	target, err := s.validateTarget(rawURL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.acquire() {
		http.Error(w, "当前下载并发已满，请稍后再试", http.StatusTooManyRequests)
		return
	}
	defer s.release()

	if s.cache != nil {
		s.cache.serve(w, r, s, target, hdrs, job)
		return
	}
	s.serveDirect(w, r, target, hdrs, job)
}

func (s *server) serveDirect(w http.ResponseWriter, r *http.Request, target *url.URL, hdrs reqHeaders, job string) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target.String(), nil)
	if err != nil {
		http.Error(w, "请求构造失败", http.StatusBadRequest)
		return
	}
	hdrs.apply(req, s.cfg.userAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	if v := r.Header.Get("Range"); v != "" {
		req.Header.Set("Range", v)
	}
	if v := r.Header.Get("If-Range"); v != "" {
		req.Header.Set("If-Range", v)
	}

	log.Printf("relay -> %s%s", target.Host, target.EscapedPath())

	resp, err := s.client.Do(req)
	if err != nil {
		if errors.Is(err, errBlockedTarget) {
			http.Error(w, errBlockedTarget.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, "无法连接目标站点", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		http.Error(w, fmt.Sprintf("目标站点返回 HTTP %d", resp.StatusCode), http.StatusBadGateway)
		return
	}
	if s.cfg.maxSize > 0 && resp.StatusCode == http.StatusOK && resp.ContentLength > s.cfg.maxSize {
		http.Error(w, "文件超过服务端大小限制", http.StatusRequestEntityTooLarge)
		return
	}
	if err := s.usage.check(resp.ContentLength); err != nil {
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	}

	name := filenameFromResponse(resp)
	totalSize := resp.ContentLength
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if t := parseContentRangeTotal(cr); t >= 0 {
			totalSize = t
		}
	}
	th := s.history.begin(job, name, target.String(), r.Header.Get("Range"), totalSize)
	status, errMsg := "done", ""
	defer func() { th.end(status, errMsg) }()

	h := w.Header()
	for _, k := range forwardRespHeaders {
		if v := resp.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	if h.Get("Content-Disposition") == "" {
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	h.Set("X-Accel-Buffering", "no")
	h.Set("Cache-Control", "no-store")

	w.WriteHeader(resp.StatusCode)

	rc := http.NewResponseController(w)
	local := newBucket(float64(s.cfg.speedLimitKbps) * 1024)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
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
			s.usage.add(int64(n))
			th.addBytes(int64(n))
			if s.usage.overQuota() {
				status, errMsg = "failed", "流量配额已用完，传输中断"
				return
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				status = "done"
			} else if r.Context().Err() != nil {
				status = "cancelled"
			} else {
				status, errMsg = "failed", "读取目标数据中断"
			}
			return
		}
	}
}

func (s *server) handleTicket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	var body struct {
		URL     string `json:"url"`
		Referer string `json:"referer"`
		Cookie  string `json:"cookie"`
		UA      string `json:"ua"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求体格式错误"})
		return
	}
	if len(body.Referer) > maxHeaderLen || len(body.Cookie) > maxHeaderLen || len(body.UA) > maxHeaderLen {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求头过长"})
		return
	}
	if _, err := s.validateTarget(body.URL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	id := s.tickets.issue(body.URL, body.Referer, body.Cookie, body.UA)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ticket": id, "expires_in": int(s.tickets.ttl.Seconds())})
}

func (s *server) handleHistory(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": s.history.list()})
	case http.MethodDelete:
		s.history.clear()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
	}
}

func (s *server) handleUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, s.usage.snapshot())
}

func parseContentRangeTotal(v string) int64 {
	i := strings.LastIndex(v, "/")
	if i < 0 {
		return -1
	}
	total := strings.TrimSpace(v[i+1:])
	if total == "" || total == "*" {
		return -1
	}
	n, err := strconv.ParseInt(total, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

func filenameFromResponse(resp *http.Response) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if v := params["filename"]; v != "" {
				if n := sanitizeFilename(v); n != "" {
					return n
				}
			}
		}
	}
	if resp.Request != nil && resp.Request.URL != nil {
		if n := filenameFromURL(resp.Request.URL); n != "" {
			return n
		}
	}
	return "download.bin"
}

func filenameFromURL(u *url.URL) string {
	p := path.Base(u.Path)
	if p == "/" || p == "." || p == "" {
		return ""
	}
	if dec, err := url.PathUnescape(p); err == nil {
		p = dec
	}
	return sanitizeFilename(p)
}

func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	name = strings.Trim(name, " .")
	if name == "" || name == "." || name == ".." {
		return ""
	}
	if rs := []rune(name); len(rs) > 150 {
		name = string(rs[:150])
	}
	return name
}

func shortErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if rs := []rune(msg); len(rs) > 120 {
		msg = string(rs[:120]) + "…"
	}
	return msg
}

func humanSize(n int64) string {
	if n <= 0 {
		return "不限"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
