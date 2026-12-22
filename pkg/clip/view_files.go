package clip

import (
	"container/list"
	"os"
	"sync"
)

// viewFiles keeps the local files an image is read from open, the most
// recently read ones up to a limit. os.File closes a descriptor only once the
// reads in flight are done, so a file can be dropped at any time.
type viewFiles struct {
	mu    sync.Mutex
	limit int
	files map[string]*list.Element
	order *list.List // most recently read first
}

type viewFile struct {
	path string
	*os.File
}

func newViewFiles(limit int) *viewFiles {
	return &viewFiles{limit: limit, files: make(map[string]*list.Element), order: list.New()}
}

// ReadAt fills dest from the file at path, or fails. A file that cannot fill
// it is dropped: it is damaged, and the next read opens what replaced it.
func (v *viewFiles) ReadAt(path string, dest []byte, offset int64) error {
	file, err := v.open(path)
	if err != nil {
		return err
	}
	if _, err := file.ReadAt(dest, offset); err != nil {
		v.drop(file)
		return err
	}
	return nil
}

func (v *viewFiles) open(path string) (*viewFile, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if element := v.files[path]; element != nil {
		v.order.MoveToFront(element)
		return element.Value.(*viewFile), nil
	}
	opened, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	file := &viewFile{path: path, File: opened}
	v.files[path] = v.order.PushFront(file)
	if v.order.Len() > v.limit {
		_ = v.removeLocked(v.order.Back())
	}
	return file, nil
}

func (v *viewFiles) drop(file *viewFile) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if element := v.files[file.path]; element != nil && element.Value.(*viewFile) == file {
		_ = v.removeLocked(element)
	}
}

func (v *viewFiles) removeLocked(element *list.Element) error {
	file := v.order.Remove(element).(*viewFile)
	delete(v.files, file.path)
	return file.Close()
}

func (v *viewFiles) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()

	var firstErr error
	for v.order.Len() > 0 {
		if err := v.removeLocked(v.order.Front()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
