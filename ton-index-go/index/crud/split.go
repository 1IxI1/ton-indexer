package crud

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type hotColdSplit struct {
	Lt    uint64
	Seqno uint64
	Utime uint64
}

func (h hotColdSplit) getSplit(key string) uint64 {
	switch key {
	case "lt":
		return h.Lt
	case "seqno":
		return h.Seqno
	case "utime":
		return h.Utime
	default:
		return h.Lt
	}
}

type splitEntry struct {
	val       hotColdSplit
	expiresAt time.Time
}

type SplitProvider struct {
	hot *pgxpool.Pool
	ttl time.Duration

	entry      atomic.Pointer[splitEntry]
	refreshing chan struct{}
}

const publishedSplitQuery = `select lt, seqno, utime from _ton_hot_cold_split where id = 1`

func newSplitProvider(hot *pgxpool.Pool, ttl time.Duration) *SplitProvider {
	return &SplitProvider{hot: hot, ttl: ttl, refreshing: make(chan struct{}, 1)}
}

// Split returns the shared routing boundary
func (s *SplitProvider) Split(ctx context.Context) (hotColdSplit, error) {
	now := time.Now()
	entry := s.entry.Load()
	if entry != nil && now.Before(entry.expiresAt) {
		return entry.val, nil
	}

	if entry != nil {
		select {
		case s.refreshing <- struct{}{}:
			go s.refresh(entry.val)
		default:
		}
		return entry.val, nil
	}

	// A cold cache may already be loading under another request's longer deadline.
	select {
	case s.refreshing <- struct{}{}:
		defer func() { <-s.refreshing }()
	case <-ctx.Done():
		return hotColdSplit{}, ctx.Err()
	}

	// Another goroutine may have refreshed while we waited.
	old := s.entry.Load()
	if old != nil {
		return old.val, nil
	}

	val, err := querySplit(ctx, s.hot)
	if err != nil {
		return hotColdSplit{}, err
	}

	s.store(val)
	return val, nil
}

func (s *SplitProvider) store(val hotColdSplit) {
	s.entry.Store(&splitEntry{
		val:       val,
		expiresAt: time.Now().Add(s.ttl),
	})
}

func (s *SplitProvider) refresh(stale hotColdSplit) {
	defer func() { <-s.refreshing }()

	time.Sleep(time.Second)

	timeout := s.ttl
	if timeout < 3*time.Second {
		timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	val, err := querySplit(ctx, s.hot)
	if err != nil {
		log.Printf(
			"hot/cold: split refresh failed, serving stale boundary: %v",
			err,
		)
		s.store(stale)
		return
	}
	s.store(val)
}

func querySplit(ctx context.Context, hot *pgxpool.Pool) (hotColdSplit, error) {
	var lt, seqno, utime int64
	err := hot.QueryRow(ctx, publishedSplitQuery).Scan(&lt, &seqno, &utime)
	if err != nil {
		return hotColdSplit{}, fmt.Errorf("published split read failed: %w", err)
	}
	return hotColdSplit{Lt: uint64(lt), Seqno: uint64(seqno), Utime: uint64(utime)}, nil
}
