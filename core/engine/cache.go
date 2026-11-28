package engine

import (
	"container/list"
	"sync"
)

// maxBlockCacheBytes caps the in-memory decrypted block cache. 16 MiB holds
// container headers, MP4 moov atoms, MKV cues and recent seek hotspots while
// staying lightweight on iOS.
const maxBlockCacheBytes = 16 << 20

type blockKey struct {
	file string
	blk  int64
}

type blockEntry struct {
	key  blockKey
	data []byte
}

// blockCache is a bounded, thread-safe LRU cache of decrypted 64 KiB blocks.
type blockCache struct {
	mu    sync.Mutex
	max   int64
	bytes int64
	ll    *list.List
	items map[blockKey]*list.Element
}

func newBlockCache(maxBytes int64) *blockCache {
	return &blockCache{
		max:   maxBytes,
		ll:    list.New(),
		items: map[blockKey]*list.Element{},
	}
}

func (c *blockCache) get(k blockKey) []byte {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.items[k]; el != nil {
		c.ll.MoveToFront(el)
		return el.Value.(*blockEntry).data
	}
	return nil
}

func (c *blockCache) put(k blockKey, data []byte) {
	if c == nil || len(data) == 0 || int64(len(data)) > c.max {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.items[k]; el != nil {
		e := el.Value.(*blockEntry)
		c.bytes += int64(len(data)) - int64(len(e.data))
		e.data = data
		c.ll.MoveToFront(el)
	} else {
		el = c.ll.PushFront(&blockEntry{key: k, data: data})
		c.items[k] = el
		c.bytes += int64(len(data))
	}
	for c.bytes > c.max {
		back := c.ll.Back()
		if back == nil {
			break
		}
		e := back.Value.(*blockEntry)
		c.ll.Remove(back)
		delete(c.items, e.key)
		c.bytes -= int64(len(e.data))
	}
}

func (c *blockCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	clear(c.items)
	c.bytes = 0
}
