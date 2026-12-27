package clip

import (
	"fmt"
	"sync"

	"github.com/beam-cloud/clip/pkg/common"
	"github.com/beam-cloud/clip/pkg/storage"
	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/rs/zerolog/log"
)

type ClipFileSystemOpts struct {
	Verbose               bool
	ContentCache          storage.ContentCache
	ContentCacheAvailable bool
	ReadTraceObserver     common.ReadTraceObserver
}

type ClipFileSystem struct {
	statelessOpens bool // Set once during FUSE Init, before requests are served.

	storage               storage.ClipStorageInterface
	root                  *FSNode
	lookupCache           map[string]*lookupCacheEntry
	contentCache          storage.ContentCache
	contentCacheReadAhead *storage.ContentCacheReadAhead
	contentCacheAvailable bool
	readTraceObserver     common.ReadTraceObserver
	cacheMutex            sync.RWMutex
	cachingStatus         map[string]bool
	cacheEventChan        chan cacheEvent
	cachingStatusMu       sync.Mutex
	viewFiles             *viewFiles
	closed                chan struct{}
	closeOnce             sync.Once
}

type lookupCacheEntry struct {
	inode *fs.Inode
	attr  fuse.Attr
}

type cacheEvent struct {
	node *FSNode
}

func NewFileSystem(s storage.ClipStorageInterface, opts ClipFileSystemOpts) (*ClipFileSystem, error) {
	cfs := &ClipFileSystem{
		storage:               s,
		lookupCache:           make(map[string]*lookupCacheEntry),
		contentCache:          opts.ContentCache,
		contentCacheReadAhead: storage.NewContentCacheReadAhead(opts.ContentCache, storage.ContentCacheReadAheadOptions{}),
		cacheEventChan:        make(chan cacheEvent, 10000),
		cachingStatus:         make(map[string]bool),
		viewFiles:             newViewFiles(clipFileViewFDCacheSize),
		contentCacheAvailable: opts.ContentCacheAvailable,
		readTraceObserver:     opts.ReadTraceObserver,
		closed:                make(chan struct{}),
	}

	metadata := s.Metadata()
	rootNode := metadata.Get("/")
	if rootNode == nil {
		return nil, common.ErrMissingArchiveRoot
	}

	cfs.root = &FSNode{
		filesystem: cfs,
		attr:       rootNode.Attr,
		clipNode:   rootNode,
	}

	go cfs.processCacheEvents()

	return cfs, nil
}

// Close ends the file system once its server has stopped. The goroutine that
// serves cacheEventChan keeps all of it in memory until then, and until the
// files still queued are stored.
func (cfs *ClipFileSystem) Close() error {
	cfs.closeOnce.Do(func() { close(cfs.closed) })
	return cfs.viewFiles.Close()
}

func (cfs *ClipFileSystem) Root() (fs.InodeEmbedder, error) {
	if cfs.root == nil {
		return nil, fmt.Errorf("root not initialized")
	}
	return cfs.root, nil
}

func (cfs *ClipFileSystem) CacheFile(node *FSNode) {
	if cfs == nil || !cfs.contentCacheAvailable || cfs.contentCache == nil || node == nil || node.clipNode == nil || node.clipNode.ContentHash == "" {
		return
	}

	hash := node.clipNode.ContentHash

	// Check and update caching status
	cfs.cachingStatusMu.Lock()
	if cfs.cachingStatus[hash] {
		cfs.cachingStatusMu.Unlock()
		return // File is already being cached or has been cached
	}
	cfs.cachingStatus[hash] = true
	cfs.cachingStatusMu.Unlock()

	// Submit cache event
	select {
	case cfs.cacheEventChan <- cacheEvent{node: node}:
	case <-cfs.closed:
	}
}

func (cfs *ClipFileSystem) clearCachingStatus(hash string) {
	cfs.cachingStatusMu.Lock()
	delete(cfs.cachingStatus, hash)
	cfs.cachingStatusMu.Unlock()
}

// processCacheEvents stores the files CacheFile queues. Once the file system
// is closed it stores those still queued, and returns.
func (cfs *ClipFileSystem) processCacheEvents() {
	for {
		select {
		case event := <-cfs.cacheEventChan:
			cfs.storeFile(event.node.clipNode)
			continue
		case <-cfs.closed:
		}
		for {
			select {
			case event := <-cfs.cacheEventChan:
				cfs.storeFile(event.node.clipNode)
			default:
				return
			}
		}
	}
}

func (cfs *ClipFileSystem) storeFile(clipNode *common.ClipNode) {
	if clipNode.DataLen <= 0 {
		return
	}
	chunks := make(chan []byte, 1)
	// A store may return before it has taken every chunk.
	stored := make(chan struct{})
	defer close(stored)

	go func() {
		defer close(chunks)
		chunkSize := int64(1 << 25) // 32Mb

		if chunkSize > clipNode.DataLen {
			chunkSize = clipNode.DataLen
		}

		for offset := int64(0); offset < clipNode.DataLen; offset += int64(chunkSize) {
			if (clipNode.DataLen - offset) < chunkSize {
				chunkSize = clipNode.DataLen - offset
			}

			fileContent := make([]byte, chunkSize) // Create a new buffer for each chunk
			nRead, err := cfs.storage.ReadFile(clipNode, fileContent, offset)
			if err != nil {
				log.Error().Err(err).Str("path", clipNode.Path).Msg("error reading file for caching")
				return
			}

			select {
			case chunks <- fileContent[:nRead]:
			case <-stored:
				return
			}
		}
	}()

	hash, err := cfs.contentCache.StoreContent(chunks, clipNode.ContentHash, struct{ RoutingKey string }{RoutingKey: clipNode.ContentHash})
	if err != nil || hash != clipNode.ContentHash {
		log.Error().Err(err).Str("path", clipNode.Path).Str("hash", clipNode.ContentHash).Msg("error storing file contents")
		cfs.clearCachingStatus(clipNode.ContentHash)
	}
}
