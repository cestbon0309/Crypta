package engine

import "testing"

func TestHeadBlocksSurviveLRUPressure(t *testing.T) {
	c := newBlockCache(4 * 1024)
	blk := make([]byte, 1024)
	c.put(blockKey{"a", 0}, blk)
	c.setHead("a")
	c.put(blockKey{"a", 1}, blk)
	for i := int64(0); i < 64; i++ {
		c.put(blockKey{"a", headPinBlocks + i}, blk)
		c.put(blockKey{"b", i}, blk)
	}
	if c.get(blockKey{"a", 0}) == nil || c.get(blockKey{"a", 1}) == nil {
		t.Fatal("pinned head block was evicted")
	}
	if c.bytes > c.max {
		t.Fatalf("LRU tier holds %d bytes, cap %d", c.bytes, c.max)
	}
	c.setHead("b")
	if c.get(blockKey{"a", 0}) != nil {
		t.Fatal("previous file's head stayed pinned")
	}
}
