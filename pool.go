package mistral2api

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

type Pool struct {
	store *Store
	mu    sync.Mutex
	sems  map[string]chan struct{}
}

func NewPool(store *Store) *Pool {
	return &Pool{store: store, sems: map[string]chan struct{}{}}
}

func (p *Pool) sem(id string) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.sems[id]
	if !ok {
		s = make(chan struct{}, 1)
		p.sems[id] = s
	}
	return s
}

func (p *Pool) tryLock(id string) (func(), bool) {
	s := p.sem(id)
	select {
	case s <- struct{}{}:
		return func() { <-s }, true
	default:
		return nil, false
	}
}

func (p *Pool) Busy(id string) bool {
	return len(p.sem(id)) > 0
}

var (
	ErrNoAccount  = errors.New("no usable account in the pool")
	ErrAllCooling = errors.New("all accounts are cooling down")
)

type AllCoolingError struct{ Until int64 }

func (e *AllCoolingError) Error() string {
	if e.Until <= 0 {
		return ErrAllCooling.Error()
	}
	return fmt.Sprintf("all accounts are cooling down until %s",
		time.Unix(e.Until, 0).Format(time.RFC3339))
}

func (p *Pool) Acquire(ctx context.Context, exclude map[string]bool) (*Account, func(), error) {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		now := time.Now()
		if acc := p.store.Choose(exclude, now); acc != nil {
			if release, ok := p.tryLock(acc.ID); ok {
				p.store.Touch(acc.ID)
				return acc, release, nil
			}
		} else {
			if p.store.CountUsable(now) == 0 {
				if p.store.EarliestCooldown() > 0 {
					return nil, nil, &AllCoolingError{Until: p.store.EarliestCooldown()}
				}
				return nil, nil, ErrNoAccount
			}
			if p.store.CountUsableExcluding(exclude, now) == 0 {
				return nil, nil, ErrNoAccount
			}
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
