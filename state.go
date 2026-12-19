package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"
)

type usageState struct {
	Day        string `json:"day"`
	DayBytes   int64  `json:"day_bytes"`
	Month      string `json:"month"`
	MonthBytes int64  `json:"month_bytes"`
}

type stateData struct {
	Usage   usageState    `json:"usage"`
	History []*taskRecord `json:"history"`
}

func (s *server) markDirty() {
	s.dirty.Store(true)
}

func (s *server) stateLoop(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.dirty.Swap(false) {
				s.saveState()
			}
		}
	}
}

func (s *server) loadState() {
	p := s.cfg.stateFile
	if p == "" {
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("读取状态文件失败: %v", err)
		}
		return
	}
	var st stateData
	if err := json.Unmarshal(b, &st); err != nil {
		log.Printf("状态文件格式错误，已忽略: %v", err)
		return
	}
	s.usage.load(st.Usage)
	s.history.load(st.History)
	log.Printf("已恢复状态文件 %s（%d 条历史记录）", p, len(st.History))
}

func (s *server) saveState() {
	p := s.cfg.stateFile
	if p == "" {
		return
	}
	st := stateData{Usage: s.usage.export(), History: s.history.export()}
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	if dir := filepath.Dir(p); dir != "." && dir != "" {
		_ = os.MkdirAll(dir, 0o700)
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		if !s.stateWarned.Swap(true) {
			log.Printf("写入状态文件失败（历史与流量统计将只保存在内存中）: %v", err)
		}
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		if !s.stateWarned.Swap(true) {
			log.Printf("替换状态文件失败: %v", err)
		}
	}
}
