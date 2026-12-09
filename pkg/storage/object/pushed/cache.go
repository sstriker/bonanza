// Package pushed provides a cache for object contents that a server
// sent to a client ahead of the client requesting them, for example as
// part of the response to resolving a tag.
package pushed

import (
	"context"
	"sync"

	"bonanza.build/pkg/storage/object"
)

type cacheEntry struct {
	contents *object.Contents
	sequence uint64
}

type queuedReference struct {
	reference object.GlobalReference
	sequence  uint64
}

// Cache of object contents that were pushed by a server. Entries are
// removed as soon as they are read, as clients typically read the
// object once and cache the parsed result elsewhere. The cache is
// bounded both in the number of objects and in their total size. If
// either limit is exceeded, the oldest entries are discarded.
type Cache struct {
	lock             sync.Mutex
	entries          map[object.GlobalReference]cacheEntry
	queue            []queuedReference
	nextSequence     uint64
	totalSizeBytes   int
	maximumCount     int
	maximumSizeBytes int
}

// NewCache creates a cache that holds the contents of up to
// maximumCount objects, whose total size does not exceed
// maximumSizeBytes.
func NewCache(maximumCount, maximumSizeBytes int) *Cache {
	return &Cache{
		entries:          map[object.GlobalReference]cacheEntry{},
		maximumCount:     maximumCount,
		maximumSizeBytes: maximumSizeBytes,
	}
}

// Put the contents of an object into the cache. Objects that are larger
// than the maximum size of the cache are ignored.
func (c *Cache) Put(reference object.GlobalReference, contents *object.Contents) {
	sizeBytes := len(contents.GetFullData())
	if c.maximumCount <= 0 || sizeBytes > c.maximumSizeBytes {
		return
	}

	c.lock.Lock()
	defer c.lock.Unlock()
	if _, ok := c.entries[reference]; ok {
		return
	}
	c.nextSequence++
	c.entries[reference] = cacheEntry{
		contents: contents,
		sequence: c.nextSequence,
	}
	c.queue = append(c.queue, queuedReference{
		reference: reference,
		sequence:  c.nextSequence,
	})
	c.totalSizeBytes += sizeBytes

	// Discard the oldest entries until the cache is within bounds.
	// The queue may contain entries that were already removed by
	// reads, or that were replaced by a more recent Put() of the
	// same object. Those are skipped.
	for len(c.entries) > c.maximumCount || c.totalSizeBytes > c.maximumSizeBytes {
		oldest := c.queue[0]
		c.queue = c.queue[1:]
		if entry, ok := c.entries[oldest.reference]; ok && entry.sequence == oldest.sequence {
			c.removeLocked(oldest.reference, entry)
		}
	}

	// Entries removed by reads leave stale elements in the queue.
	// Compact it once it holds considerably more elements than the
	// cache, so that its size remains proportional to the cache's.
	if len(c.queue) > 2*len(c.entries)+16 {
		queue := make([]queuedReference, 0, len(c.entries))
		for _, q := range c.queue {
			if entry, ok := c.entries[q.reference]; ok && entry.sequence == q.sequence {
				queue = append(queue, q)
			}
		}
		c.queue = queue
	}
}

func (c *Cache) removeLocked(reference object.GlobalReference, entry cacheEntry) {
	delete(c.entries, reference)
	c.totalSizeBytes -= len(entry.contents.GetFullData())
}

func (c *Cache) take(reference object.GlobalReference) (*object.Contents, bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	entry, ok := c.entries[reference]
	if !ok {
		return nil, false
	}
	c.removeLocked(reference, entry)
	return entry.contents, true
}

type downloader struct {
	base  object.Downloader[object.GlobalReference]
	cache *Cache
}

// NewDownloader creates a decorator for an object downloader that first
// checks whether the contents of the requested object were pushed by
// the server. If not, the object is downloaded from the base
// downloader.
func NewDownloader(base object.Downloader[object.GlobalReference], cache *Cache) object.Downloader[object.GlobalReference] {
	return &downloader{
		base:  base,
		cache: cache,
	}
}

func (d *downloader) DownloadObject(ctx context.Context, reference object.GlobalReference) (*object.Contents, error) {
	if contents, ok := d.cache.take(reference); ok {
		return contents, nil
	}
	return d.base.DownloadObject(ctx, reference)
}
