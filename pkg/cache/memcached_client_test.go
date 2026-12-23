package cache_test

import (
	"context"
	"sync"

	"github.com/grafana/gomemcache/memcache"
)

type mockMemcache struct {
	sync.RWMutex
	contents map[string][]byte
}

func newMockMemcache() *mockMemcache {
	return &mockMemcache{
		contents: map[string][]byte{},
	}
}

func (m *mockMemcache) GetMulti(_ context.Context, keys []string, _ ...memcache.Option) (map[string]*memcache.Item, error) {
	m.RLock()
	defer m.RUnlock()
	result := map[string]*memcache.Item{}
	for _, k := range keys {
		if c, ok := m.contents[k]; ok {
			result[k] = &memcache.Item{
				Value: c,
			}
		}
	}
	return result, nil
}

func (m *mockMemcache) Set(item *memcache.Item) error {
	m.Lock()
	defer m.Unlock()
	m.contents[item.Key] = item.Value
	return nil
}

func (m *mockMemcache) Get(key string, _ ...memcache.Option) (*memcache.Item, error) {
	m.RLock()
	defer m.RUnlock()

	if c, ok := m.contents[key]; ok {
		return &memcache.Item{
			Value: c,
		}, nil
	}

	return nil, memcache.ErrCacheMiss
}

func (m *mockMemcache) Delete(key string, _ ...memcache.Option) error {
	m.Lock()
	defer m.Unlock()
	delete(m.contents, key)
	return nil
}

func (m *mockMemcache) Close() {
}
