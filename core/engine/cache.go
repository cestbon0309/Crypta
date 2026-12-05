package engine

import (
	"container/list"
	"context"
	"sync"
)

// maxBlockCacheBytes caps the in-memory decrypted block cache. 64 MiB holds
// large MP4 moov atoms (up to ~10 MiB), initial playback keyframes, and
// recent seek hotspots simultaneously while staying lightweight on iOS.
const maxBlockCacheBytes = 64 << 20

// maxWaitAhead is how far (in blocks, 8 MiB) ahead of an in-flight stream's
// cursor a reader still waits for it instead of opening its own range.
const maxWaitAhead = 128

type blockKey struct {
	file string
	blk  int64
}

// headPinBlocks (16 MiB) is the leading region of the playing file that is
// kept out of LRU eviction: players re-read the MP4 index and first samples
// on every seek, and refetching them costs a full remote round trip.
const headPinBlocks = 256

type blockEntry struct {
	key  blockKey
	data []byte
	head bool
}

// rangeFlight tracks an in-flight sequential remote read of blocks [start, end]
// for a single fileKey so concurrent readers wait for blocks already on the
// wire instead of issuing duplicate remote requests.
type rangeFlight struct {
	mu      sync.Mutex
	file    string
	gen     uint64
	start   int64
	end     int64 // inclusive
	nextBlk int64 // blocks in [start, nextBlk) have been stored in cache
	done    bool
	notify  chan struct{}

	// A lingering flight outlived the request that opened it; demand is the
	// highest block a later reader asked for, and paces its read-ahead.
	lingering bool
	demand    int64
	demandCh  chan struct{}
}

func (rf *rangeFlight) advance(nextBlk int64) {
	rf.mu.Lock()
	if nextBlk > rf.nextBlk && !rf.done {
		rf.nextBlk = nextBlk
		close(rf.notify)
		rf.notify = make(chan struct{})
	}
	rf.mu.Unlock()
}

func (rf *rangeFlight) finish() {
	rf.mu.Lock()
	if !rf.done {
		rf.done = true
		close(rf.notify)
	}
	rf.mu.Unlock()
}

// blockCache is a bounded, thread-safe LRU cache of decrypted 64 KiB blocks
// with in-flight range deduplication.
type blockCache struct {
	mu    sync.Mutex
	gen   uint64
	max   int64
	bytes int64
	ll    *list.List
	// head holds the pinned leading blocks of headFile, outside the LRU budget.
	head     *list.List
	headFile string
	items    map[blockKey]*list.Element
	flights  map[string][]*rangeFlight
}

func newBlockCache(maxBytes int64) *blockCache {
	return &blockCache{
		max:     maxBytes,
		ll:      list.New(),
		head:    list.New(),
		items:   map[blockKey]*list.Element{},
		flights: map[string][]*rangeFlight{},
	}
}

func (c *blockCache) get(k blockKey) []byte {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.items[k]; el != nil {
		e := el.Value.(*blockEntry)
		if !e.head {
			c.ll.MoveToFront(el)
		}
		return e.data
	}
	return nil
}

// setHead pins the leading blocks of file, releasing the previous file's.
func (c *blockCache) setHead(file string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.headFile == file {
		return
	}
	for el := c.head.Front(); el != nil; el = el.Next() {
		delete(c.items, el.Value.(*blockEntry).key)
	}
	c.head.Init()
	c.headFile = file
	for blk := int64(0); blk < headPinBlocks; blk++ {
		if el := c.items[blockKey{file, blk}]; el != nil {
			e := c.ll.Remove(el).(*blockEntry)
			c.bytes -= int64(len(e.data))
			e.head = true
			c.items[e.key] = c.head.PushFront(e)
		}
	}
}

func (c *blockCache) has(k blockKey) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	_, ok := c.items[k]
	c.mu.Unlock()
	return ok
}

// cachedRunLen returns how many consecutive blocks starting at startBlk are
// currently cached in RAM, capped at maxNeed.
func (c *blockCache) cachedRunLen(file string, startBlk, maxNeed int64) int64 {
	if c == nil || maxNeed <= 0 {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var n int64
	for n < maxNeed {
		if c.items[blockKey{file, startBlk + n}] == nil {
			break
		}
		n++
	}
	return n
}

func (c *blockCache) put(k blockKey, data []byte) {
	if c == nil || len(data) == 0 || int64(len(data)) > c.max {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(k, data)
}

// putIfGen stores data only if the cache has not been cleared since gen.
// Returns false if a clear() invalidated gen so background drainers stop promptly.
func (c *blockCache) putIfGen(gen uint64, k blockKey, data []byte) bool {
	if c == nil || len(data) == 0 || int64(len(data)) > c.max {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return false
	}
	c.putLocked(k, data)
	return true
}

func (c *blockCache) putLocked(k blockKey, data []byte) {
	if el := c.items[k]; el != nil {
		e := el.Value.(*blockEntry)
		e.data, data = data, e.data
		if e.head {
			return
		}
		c.bytes += int64(len(e.data)) - int64(len(data))
		c.ll.MoveToFront(el)
	} else if k.file == c.headFile && k.blk < headPinBlocks {
		c.items[k] = c.head.PushFront(&blockEntry{key: k, data: data, head: true})
		return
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
	c.gen++
	c.ll.Init()
	c.head.Init()
	clear(c.items)
	c.bytes = 0
	var stale []*rangeFlight
	for _, list := range c.flights {
		stale = append(stale, list...)
	}
	clear(c.flights)
	c.mu.Unlock()
	for _, rf := range stale {
		rf.finish()
	}
}

func (c *blockCache) beginFlight(file string, start, end int64) *rangeFlight {
	if c == nil || start > end {
		return nil
	}
	c.mu.Lock()
	rf := &rangeFlight{
		file:    file,
		gen:     c.gen,
		start:   start,
		end:     end,
		nextBlk: start,
		notify:  make(chan struct{}),
	}
	c.flights[file] = append(c.flights[file], rf)
	c.mu.Unlock()
	return rf
}

func (c *blockCache) endFlight(rf *rangeFlight) {
	if c == nil || rf == nil {
		return
	}
	c.mu.Lock()
	list := c.flights[rf.file]
	for i, f := range list {
		if f == rf {
			list[i] = list[len(list)-1]
			list = list[:len(list)-1]
			break
		}
	}
	if len(list) == 0 {
		delete(c.flights, rf.file)
	} else {
		c.flights[rf.file] = list
	}
	c.mu.Unlock()
	rf.finish()
}

// findFlightLocked returns the best active flight covering blk within a
// reasonable distance (at most 128 blocks = 8 MiB ahead of its current cursor).
func (c *blockCache) findFlightLocked(file string, blk int64) *rangeFlight {
	var best *rangeFlight
	var bestDist int64 = maxWaitAhead + 1
	for _, rf := range c.flights[file] {
		if blk < rf.start || blk > rf.end {
			continue
		}
		rf.mu.Lock()
		done, next := rf.done, rf.nextBlk
		rf.mu.Unlock()
		if done || blk < next {
			continue
		}
		dist := blk - next
		if dist < bestDist {
			best = rf
			bestDist = dist
		}
	}
	return best
}

func (c *blockCache) hasFlight(file string, blk int64) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.findFlightLocked(file, blk) != nil
}

// noteDemand tells lingering flights of file that a reader wants blk.
func (c *blockCache) noteDemand(file string, blk int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rf := range c.flights[file] {
		if blk < rf.start || blk > rf.end {
			continue
		}
		rf.mu.Lock()
		// A reader far ahead of the stream opens its own remote range; it
		// must not make this one download everything in between.
		if rf.lingering && blk > rf.demand && blk-rf.nextBlk <= maxWaitAhead {
			rf.demand = blk
			select {
			case rf.demandCh <- struct{}{}:
			default:
			}
		}
		rf.mu.Unlock()
	}
}

// nextFlightStart returns the smallest active flight start strictly greater
// than afterBlk for file whose span is at least minSpan blocks, so a new
// remote open caps its range before large parallel prefetch flights without
// getting fragmented by tiny 1-2 block player probes.
func (c *blockCache) nextFlightStart(file string, afterBlk, minSpan int64) (int64, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var best int64
	found := false
	for _, rf := range c.flights[file] {
		if rf.end-rf.start+1 < minSpan {
			continue
		}
		if rf.start > afterBlk && (!found || rf.start < best) {
			best = rf.start
			found = true
		}
	}
	return best, found
}

// waitBlock returns the cached block for (file, blk), waiting if an in-flight
// remote fetch is already pulling it. Returns nil if no flight covers blk, the
// flight finishes without caching blk, or ctx is canceled.
func (c *blockCache) waitBlock(ctx context.Context, file string, blk int64) []byte {
	if c == nil {
		return nil
	}
	key := blockKey{file, blk}
	if data := c.get(key); data != nil {
		return data
	}
	for {
		c.mu.Lock()
		if el := c.items[key]; el != nil {
			c.ll.MoveToFront(el)
			data := el.Value.(*blockEntry).data
			c.mu.Unlock()
			return data
		}
		rf := c.findFlightLocked(file, blk)
		c.mu.Unlock()
		if rf == nil {
			return nil
		}
		for {
			if data := c.get(key); data != nil {
				return data
			}
			rf.mu.Lock()
			if rf.done || blk < rf.nextBlk {
				rf.mu.Unlock()
				break
			}
			ch := rf.notify
			rf.mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return nil
			}
		}
		if data := c.get(key); data != nil {
			return data
		}
		// Flight ended without caching blk; loop once more in case another flight covers it.
	}
}
