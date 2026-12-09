// Package pushed provides a cache for object contents that a server
// sent to a client ahead of the client requesting them, for example as
// part of the response to resolving a tag.
package pushed

import (
	"context"
	"sync"

	"bonanza.build/pkg/storage/object"
)

// Cache of object contents that were pushed by a server. Entries are
// removed as soon as they are read, as clients typically read the
// object once and cache the parsed result elsewhere. If the cache is
// full, the oldest entry is discarded.
type Cache struct {
	lock         sync.Mutex
	entries      map[object.GlobalReference]*object.Contents
	order        []object.GlobalReference
	next         int
	maximumCount int
}

// NewCache creates a cache that holds the contents of up to
// maximumCount objects.
func NewCache(maximumCount int) *Cache {
	return &Cache{
		entries:      make(map[object.GlobalReference]*object.Contents, maximumCount),
		order:        make([]object.GlobalReference, 0, maximumCount),
		maximumCount: maximumCount,
	}
}

// Put the contents of an object into the cache.
func (c *Cache) Put(reference object.GlobalReference, contents *object.Contents) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if _, ok := c.entries[reference]; ok {
		return
	}
	if len(c.order) < c.maximumCount {
		c.order = append(c.order, reference)
	} else {
		// Overwrite the oldest entry. It may already have been
		// removed by a read, in which case this is a no-op.
		delete(c.entries, c.order[c.next])
		c.order[c.next] = reference
		c.next = (c.next + 1) % c.maximumCount
	}
	c.entries[reference] = contents
}

func (c *Cache) take(reference object.GlobalReference) (*object.Contents, bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	contents, ok := c.entries[reference]
	if ok {
		delete(c.entries, reference)
	}
	return contents, ok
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
