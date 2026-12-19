package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const version = "1.1.0"

type config struct {
	listen        string
	token         string
	maxConcurrent int
	maxSize       int64
	allowHosts    []string
	blockHosts    []string
	proxy         *url.URL
	userAgent     string
	allowPrivate  bool
	headerTimeout time.Duration

	speedLimitKbps  int
	globalSpeedKbps int
	dailyQuotaMB    int64
	monthlyQuotaMB  int64
	cacheDir        string
	cacheTTLMin     int
	cacheMaxMB      int64
	stateFile       string
}

type server struct {
	cfg         config
	client      *http.Client
	sem         chan struct{}
	limiter     *bucket
	usage       *usageTracker
	history     *historyStore
	tickets     *ticketStore
	cache       *cacheStore
	dirty       atomic.Bool
	stateWarned atomic.Bool
}

func envStr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
		log.Printf("忽略无效的 %s=%q，使用默认值 %d", key, v, def)
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	return def
}

func loadConfig() config {
	cfg := config{
		listen:        envStr("RELAY_LISTEN", ":8080"),
		token:         envStr("RELAY_TOKEN", ""),
		maxConcurrent: envInt("RELAY_MAX_CONCURRENT", 8),
		maxSize:       int64(envInt("RELAY_MAX_SIZE_MB", 0)) * 1024 * 1024,
		userAgent:     envStr("RELAY_UA", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"),
		allowPrivate:  envBool("RELAY_ALLOW_PRIVATE", false),
		headerTimeout: 30 * time.Second,

		speedLimitKbps:  envInt("RELAY_SPEED_LIMIT_KBPS", 0),
		globalSpeedKbps: envInt("RELAY_GLOBAL_SPEED_KBPS", 0),
		dailyQuotaMB:    int64(envInt("RELAY_DAILY_QUOTA_MB", 0)),
		monthlyQuotaMB:  int64(envInt("RELAY_MONTHLY_QUOTA_MB", 0)),
		cacheDir:        envStr("RELAY_CACHE_DIR", ""),
		cacheTTLMin:     envInt("RELAY_CACHE_TTL_MIN", 60),
		cacheMaxMB:      int64(envInt("RELAY_CACHE_MAX_MB", 2048)),
		stateFile:       envStr("RELAY_STATE_FILE", "relay-dl-state.json"),
	}
	for _, h := range strings.Split(envStr("RELAY_ALLOW_HOSTS", ""), ",") {
		if h = strings.TrimSpace(strings.ToLower(h)); h != "" {
			cfg.allowHosts = append(cfg.allowHosts, h)
		}
	}
	for _, h := range strings.Split(envStr("RELAY_BLOCK_HOSTS", ""), ",") {
		if h = strings.TrimSpace(strings.ToLower(h)); h != "" {
			cfg.blockHosts = append(cfg.blockHosts, h)
		}
	}
	if p := envStr("RELAY_UPSTREAM_PROXY", ""); p != "" {
		u, err := url.Parse(p)
		if err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "socks5") {
			cfg.proxy = u
		} else {
			log.Printf("忽略无效的 RELAY_UPSTREAM_PROXY=%q（支持 http/https/socks5）", p)
		}
	}
	if cfg.maxConcurrent > 128 {
		cfg.maxConcurrent = 128
	}
	if cfg.cacheTTLMin <= 0 {
		cfg.cacheTTLMin = 60
	}
	return cfg
}

func main() {
	showVersion := flag.Bool("version", false, "打印版本号")
	flag.Parse()
	if *showVersion {
		fmt.Println("relay-dl", version)
		return
	}

	cfg := loadConfig()
	generated := false
	if cfg.token == "" {
		cfg.token = randomToken()
		generated = true
	}

	s := &server{
		cfg:     cfg,
		client:  newHTTPClient(cfg),
		sem:     make(chan struct{}, cfg.maxConcurrent),
		limiter: newBucket(float64(cfg.globalSpeedKbps) * 1024),
		usage:   newUsageTracker(cfg.dailyQuotaMB*1024*1024, cfg.monthlyQuotaMB*1024*1024),
		history: newHistoryStore(),
		tickets: newTicketStore(10 * time.Minute),
	}
	s.usage.onChange = s.markDirty
	s.history.onChange = s.markDirty

	if cfg.cacheDir != "" {
		if err := os.MkdirAll(cfg.cacheDir, 0o700); err != nil {
			log.Printf("缓存目录不可用，已关闭缓存模式: %v", err)
		} else {
			s.cache = newCacheStore(cfg, s.client)
			go s.cache.cleanupLoop(context.Background())
		}
	}

	s.loadState()
	go s.stateLoop(context.Background())

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/healthz", handleHealth)
	mux.HandleFunc("/api/info", s.handleInfo)
	mux.HandleFunc("/api/probe", s.auth(s.handleProbe))
	mux.HandleFunc("/api/fetch", s.handleFetch)
	mux.HandleFunc("/api/ticket", s.auth(s.handleTicket))
	mux.HandleFunc("/api/history", s.auth(s.handleHistory))
	mux.HandleFunc("/api/usage", s.auth(s.handleUsage))

	httpSrv := &http.Server{
		Addr:              cfg.listen,
		Handler:           withLogging(mux),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		<-ch
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
		s.saveState()
	}()

	log.Printf("relay-dl %s 启动，监听 %s", version, cfg.listen)
	log.Printf("并发上限 %d，大小限制 %s，上游代理 %v", cfg.maxConcurrent, humanSize(cfg.maxSize), cfg.proxy != nil)
	if cfg.speedLimitKbps > 0 || cfg.globalSpeedKbps > 0 {
		log.Printf("限速: 单连接 %d KB/s，全局 %d KB/s", cfg.speedLimitKbps, cfg.globalSpeedKbps)
	}
	if cfg.dailyQuotaMB > 0 || cfg.monthlyQuotaMB > 0 {
		log.Printf("流量配额: 每日 %d MB，每月 %d MB", cfg.dailyQuotaMB, cfg.monthlyQuotaMB)
	}
	if s.cache != nil {
		log.Printf("缓存模式: 目录 %s，TTL %d 分钟，上限 %d MB", cfg.cacheDir, cfg.cacheTTLMin, cfg.cacheMaxMB)
	}
	if generated {
		log.Printf("未设置 RELAY_TOKEN，本次启动的临时令牌: %s", cfg.token)
	} else {
		log.Printf("已启用访问令牌（RELAY_TOKEN）")
	}
	if cfg.allowPrivate {
		log.Printf("警告: RELAY_ALLOW_PRIVATE 已开启，允许访问内网地址")
	}

	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("服务启动失败: %v", err)
	}
}

func randomToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "relay-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b)
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte("ok\n"))
}

func (s *server) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"version":        version,
		"auth_required":  s.cfg.token != "",
		"max_concurrent": s.cfg.maxConcurrent,
		"max_size":       s.cfg.maxSize,
		"cache_enabled":  s.cache != nil,
	})
}

func (s *server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="relay-dl"`)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func (s *server) authorized(r *http.Request) bool {
	tok := ""
	if h := r.Header.Get("Authorization"); len(h) >= 7 && strings.EqualFold(h[:7], "bearer ") {
		tok = strings.TrimSpace(h[7:])
	}
	if tok == "" {
		tok = r.Header.Get("X-Relay-Token")
	}
	if tok == "" {
		tok = r.URL.Query().Get("token")
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(s.cfg.token)) == 1
}

func (s *server) acquire() bool {
	select {
	case s.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *server) release() {
	<-s.sem
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("Referrer-Policy", "no-referrer")
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path != "/healthz" {
			log.Printf("%s %s %s %d %s", clientIP(r), r.Method, r.URL.Path, rec.status, time.Since(start).Round(time.Millisecond))
		}
	})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
