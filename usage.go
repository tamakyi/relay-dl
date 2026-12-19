package main

import (
	"fmt"
	"sync"
	"time"
)

type usageTracker struct {
	mu           sync.Mutex
	day          string
	dayBytes     int64
	month        string
	monthBytes   int64
	dailyQuota   int64
	monthlyQuota int64
	onChange     func()
}

func newUsageTracker(dailyQuota, monthlyQuota int64) *usageTracker {
	u := &usageTracker{dailyQuota: dailyQuota, monthlyQuota: monthlyQuota}
	u.roll(time.Now())
	return u
}

// roll resets counters when the local day or month changes. Caller holds u.mu.
func (u *usageTracker) roll(now time.Time) {
	d := now.Format("2006-01-02")
	m := now.Format("2006-01")
	if u.day != d {
		u.day = d
		u.dayBytes = 0
	}
	if u.month != m {
		u.month = m
		u.monthBytes = 0
	}
}

func (u *usageTracker) add(n int64) {
	if n <= 0 {
		return
	}
	u.mu.Lock()
	u.roll(time.Now())
	u.dayBytes += n
	u.monthBytes += n
	u.mu.Unlock()
	if u.onChange != nil {
		u.onChange()
	}
}

// check returns an error if a request of the given size should be rejected.
// size < 0 means the size is unknown (only already-exhausted quotas reject).
func (u *usageTracker) check(size int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.roll(time.Now())
	if u.dailyQuota > 0 {
		if u.dayBytes >= u.dailyQuota {
			return fmt.Errorf("今日流量配额已用完（%s）", humanSize(u.dailyQuota))
		}
		if size > 0 && u.dayBytes+size > u.dailyQuota {
			return fmt.Errorf("文件大小超出今日剩余配额（剩余 %s）", humanSize(u.dailyQuota-u.dayBytes))
		}
	}
	if u.monthlyQuota > 0 {
		if u.monthBytes >= u.monthlyQuota {
			return fmt.Errorf("本月流量配额已用完（%s）", humanSize(u.monthlyQuota))
		}
		if size > 0 && u.monthBytes+size > u.monthlyQuota {
			return fmt.Errorf("文件大小超出本月剩余配额（剩余 %s）", humanSize(u.monthlyQuota-u.monthBytes))
		}
	}
	return nil
}

// overQuota reports whether a quota has been exhausted, used to cut a running stream.
func (u *usageTracker) overQuota() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.roll(time.Now())
	if u.dailyQuota > 0 && u.dayBytes >= u.dailyQuota {
		return true
	}
	if u.monthlyQuota > 0 && u.monthBytes >= u.monthlyQuota {
		return true
	}
	return false
}

type usageSnapshot struct {
	Day          string `json:"day"`
	DayBytes     int64  `json:"day_bytes"`
	Month        string `json:"month"`
	MonthBytes   int64  `json:"month_bytes"`
	DailyQuota   int64  `json:"daily_quota"`
	MonthlyQuota int64  `json:"monthly_quota"`
}

func (u *usageTracker) snapshot() usageSnapshot {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.roll(time.Now())
	return usageSnapshot{
		Day: u.day, DayBytes: u.dayBytes,
		Month: u.month, MonthBytes: u.monthBytes,
		DailyQuota: u.dailyQuota, MonthlyQuota: u.monthlyQuota,
	}
}

func (u *usageTracker) export() usageState {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.roll(time.Now())
	return usageState{Day: u.day, DayBytes: u.dayBytes, Month: u.month, MonthBytes: u.monthBytes}
}

func (u *usageTracker) load(st usageState) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.day = st.Day
	u.dayBytes = st.DayBytes
	u.month = st.Month
	u.monthBytes = st.MonthBytes
	u.roll(time.Now())
}
