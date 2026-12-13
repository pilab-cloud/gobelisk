package sip

import (
	"io"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

type item[T comparable] struct {
	value      T
	lastAccess int64
}

// TTLMap is a generic key[K]-value[T] map that expires items after a given TTL.
type TTLMap[K comparable, T comparable] struct {
	m      map[K]*item[T]
	l      sync.Mutex
	ticker *time.Ticker
	done   chan struct{}
	wg     sync.WaitGroup
	closed bool
	maxTTL int
}

// NewTTLMap creates a new TTLMap with the given TTL in seconds.
func NewTTLMap[K comparable, T comparable](maxTTL int) *TTLMap[K, T] {
	ticker := time.NewTicker(time.Second)
	m := &TTLMap[K, T]{
		m:      make(map[K]*item[T]),
		ticker: ticker,
		done:   make(chan struct{}),
		maxTTL: maxTTL,
	}

	// Start a goroutine to clean up expired items.
	m.wg.Add(1)
	go m.expirationHandler(ticker)

	return m
}

// Len returns the number of items in the map.
func (m *TTLMap[K, T]) Len() int {
	m.l.Lock()
	defer m.l.Unlock()
	return len(m.m)
}

// expirationHandler periodically checks for expired items and removes them.
func (m *TTLMap[K, T]) expirationHandler(ticker *time.Ticker) {
	defer m.wg.Done()
	for {
		select {
		case <-m.done:
			return
		case now := <-ticker.C:
			var toClose []io.Closer
			m.l.Lock()
			for k, v := range m.m {
				if now.Unix()-v.lastAccess > int64(m.maxTTL) {
					delete(m.m, k)
					if closer, ok := any(v.value).(io.Closer); ok {
						toClose = append(toClose, closer)
					}
					log.Info().Msgf("Removed expired item: %v - %+v", k, v.value)
				}
			}
			m.l.Unlock()
			for _, c := range toClose {
				_ = c.Close()
			}
		}
	}
}

func (m *TTLMap[K, T]) PutWithTTL(k K, v T, ttl int) {
	m.l.Lock()
	defer m.l.Unlock()

	m.m[k] = &item[T]{value: v, lastAccess: time.Now().Unix() + (int64(m.maxTTL) - int64(ttl))}
}

// debug prints out the items in the map.
func (m *TTLMap[K, T]) debug() {
	m.l.Lock()
	defer m.l.Unlock()

	for k, v := range m.m {
		log.Info().Interface("key", k).
			Interface("value", v.value).
			Msgf("Item: %T - %T", k, v.value)
	}
}

// Put adds a new item to the map or updates an existing one.
func (m *TTLMap[K, T]) Put(k K, v T) {
	m.l.Lock()
	defer m.l.Unlock()

	it, ok := m.m[k]
	if !ok {
		m.m[k] = &item[T]{value: v, lastAccess: time.Now().Unix()}
	} else {
		it.value = v
		it.lastAccess = time.Now().Unix()
	}
}

// Get retrieves the value for the given key and returns true if the item exists.
func (m *TTLMap[K, T]) Get(k K) (T, bool) {
	m.l.Lock()
	defer m.l.Unlock()

	var v T
	if it, ok := m.m[k]; ok {
		if time.Now().Unix()-it.lastAccess > int64(m.maxTTL) {
			delete(m.m, k)
			return v, false
		}
		v = it.value
		it.lastAccess = time.Now().Unix()
		return v, true
	}

	return v, false
}

func (m *TTLMap[K, T]) Delete(k K) {
	m.l.Lock()
	defer m.l.Unlock()

	delete(m.m, k)
}

func (m *TTLMap[K, T]) Keys() []K {
	m.l.Lock()
	defer m.l.Unlock()

	keys := make([]K, 0, len(m.m))
	for k := range m.m {
		keys = append(keys, k)
	}

	return keys
}

// GetAndDelete retrieves and removes the item for k.
func (m *TTLMap[K, T]) GetAndDelete(k K) (T, bool) {
	m.l.Lock()
	defer m.l.Unlock()

	v, ok := m.m[k]
	if ok {
		delete(m.m, k)
		return v.value, ok
	}

	var r T
	return r, ok
}

// Close stops the expiration handler and releases any resources held by the TTLMap.
func (m *TTLMap[K, T]) Close() error {
	m.l.Lock()
	if m.closed {
		m.l.Unlock()
		return nil
	}
	m.closed = true
	ticker := m.ticker
	m.ticker = nil
	close(m.done)
	m.l.Unlock()

	if ticker != nil {
		ticker.Stop()
	}
	m.wg.Wait()

	return nil
}
