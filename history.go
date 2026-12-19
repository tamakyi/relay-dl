package main

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

type taskRecord struct {
	ID         string    `json:"id"`
	Job        string    `json:"job,omitempty"`
	Name       string    `json:"name"`
	URL        string    `json:"url"`
	Size       int64     `json:"size"`
	Bytes      int64     `json:"bytes"`
	Status     string    `json:"status"` // running | done | failed | cancelled
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	Range      string    `json:"range,omitempty"`
	Parts      int       `json:"parts"`
}

// historyStore keeps the most recent download tasks in memory.
// Requests sharing the same job id are merged into one record.
type historyStore struct {
	mu       sync.Mutex
	items    []*taskRecord // newest first
	index    map[string]*taskRecord
	limit    int
	onChange func()
}

func newHistoryStore() *historyStore {
	return &historyStore{index: map[string]*taskRecord{}, limit: 200}
}

func newTaskID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type taskHandle struct {
	h   *historyStore
	rec *taskRecord
}

func (h *historyStore) begin(job, name, rawurl, rng string, size int64) *taskHandle {
	h.mu.Lock()
	if job != "" {
		if rec, ok := h.index[job]; ok {
			merge := rec.Parts > 0 || (rec.Status == "done" && time.Since(rec.FinishedAt) < 10*time.Second)
			if merge {
				rec.Parts++
				if size > rec.Size {
					rec.Size = size
				}
				h.mu.Unlock()
				return &taskHandle{h: h, rec: rec}
			}
		}
	}
	rec := &taskRecord{
		ID:        newTaskID(),
		Job:       job,
		Name:      name,
		URL:       rawurl,
		Size:      size,
		Status:    "running",
		StartedAt: time.Now(),
		Range:     rng,
		Parts:     1,
	}
	h.items = append([]*taskRecord{rec}, h.items...)
	if job != "" {
		h.index[job] = rec
	}
	for len(h.items) > h.limit {
		old := h.items[len(h.items)-1]
		h.items = h.items[:len(h.items)-1]
		if old.Job != "" && h.index[old.Job] == old {
			delete(h.index, old.Job)
		}
	}
	h.mu.Unlock()
	if h.onChange != nil {
		h.onChange()
	}
	return &taskHandle{h: h, rec: rec}
}

func (t *taskHandle) addBytes(n int64) {
	if n <= 0 {
		return
	}
	t.h.mu.Lock()
	t.rec.Bytes += n
	t.h.mu.Unlock()
}

func (t *taskHandle) end(status, errMsg string) {
	t.h.mu.Lock()
	if status == "failed" || status == "cancelled" {
		t.rec.Status = status
		if errMsg != "" {
			t.rec.Error = errMsg
		}
	}
	t.rec.Parts--
	if t.rec.Parts <= 0 {
		t.rec.Parts = 0
		if t.rec.Status == "running" {
			t.rec.Status = "done"
		}
		t.rec.FinishedAt = time.Now()
	}
	t.h.mu.Unlock()
	if t.h.onChange != nil {
		t.h.onChange()
	}
}

func (h *historyStore) list() []taskRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]taskRecord, 0, len(h.items))
	for _, r := range h.items {
		out = append(out, *r)
	}
	return out
}

func (h *historyStore) clear() {
	h.mu.Lock()
	h.items = nil
	h.index = map[string]*taskRecord{}
	h.mu.Unlock()
	if h.onChange != nil {
		h.onChange()
	}
}

func (h *historyStore) export() []*taskRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*taskRecord, 0, len(h.items))
	for _, r := range h.items {
		cp := *r
		out = append(out, &cp)
	}
	return out
}

func (h *historyStore) load(items []*taskRecord) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.items = nil
	h.index = map[string]*taskRecord{}
	now := time.Now()
	for _, r := range items {
		if r == nil {
			continue
		}
		if r.Status == "running" {
			r.Status = "cancelled"
			r.Error = "服务重启中断"
			r.FinishedAt = now
			r.Parts = 0
		}
		h.items = append(h.items, r)
		if r.Job != "" {
			h.index[r.Job] = r
		}
	}
}
