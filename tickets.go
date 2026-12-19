package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const maxHeaderLen = 8192

// reqHeaders are optional per-request upstream headers (anti-hotlink support).
type reqHeaders struct {
	Referer string
	Cookie  string
	UA      string
}

func (h reqHeaders) apply(req *http.Request, defaultUA string) {
	ua := h.UA
	if ua == "" {
		ua = defaultUA
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if h.Referer != "" {
		req.Header.Set("Referer", h.Referer)
	}
	if h.Cookie != "" {
		req.Header.Set("Cookie", h.Cookie)
	}
}

func decodeHeader(r *http.Request, name string) (string, error) {
	v := r.Header.Get(name)
	if v == "" {
		return "", nil
	}
	if len(v) > maxHeaderLen*2 {
		return "", errors.New("请求头过长")
	}
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return "", fmt.Errorf("请求头 %s 格式错误", name)
	}
	if len(b) > maxHeaderLen {
		return "", errors.New("请求头过长")
	}
	return string(b), nil
}

func headersFromRequest(r *http.Request) (reqHeaders, error) {
	var h reqHeaders
	var err error
	if h.Referer, err = decodeHeader(r, "X-Relay-Referer"); err != nil {
		return h, err
	}
	if h.Cookie, err = decodeHeader(r, "X-Relay-Cookie"); err != nil {
		return h, err
	}
	if h.UA, err = decodeHeader(r, "X-Relay-UA"); err != nil {
		return h, err
	}
	return h, nil
}

type ticket struct {
	URL     string
	Referer string
	Cookie  string
	UA      string
	Expires time.Time
}

// ticketStore holds short-lived download tickets so that browser-native
// downloads do not have to carry the access token in the URL.
type ticketStore struct {
	mu  sync.Mutex
	m   map[string]*ticket
	ttl time.Duration
}

func newTicketStore(ttl time.Duration) *ticketStore {
	return &ticketStore{m: map[string]*ticket{}, ttl: ttl}
}

func (t *ticketStore) issue(rawurl, referer, cookie, ua string) string {
	id := newTaskID() + newTaskID()
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for k, v := range t.m {
		if now.After(v.Expires) {
			delete(t.m, k)
		}
	}
	t.m[id] = &ticket{URL: rawurl, Referer: referer, Cookie: cookie, UA: ua, Expires: now.Add(t.ttl)}
	return id
}

func (t *ticketStore) get(id string) (*ticket, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.m[id]
	if !ok {
		return nil, false
	}
	if time.Now().After(v.Expires) {
		delete(t.m, id)
		return nil, false
	}
	return v, true
}
