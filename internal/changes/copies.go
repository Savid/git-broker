package changes

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// heldCopy is a copy of a repo that something works with.
type heldCopy struct {
	busy  chan struct{} // held by the one fetch into it
	users int
}

// take marks a copy as used, until leave. It is not removed meanwhile.
func (r *Reader) take(bare string) *heldCopy {
	r.mu.Lock()
	defer r.mu.Unlock()

	c, ok := r.copies[bare]
	if !ok {
		c = &heldCopy{busy: make(chan struct{}, 1)}
		r.copies[bare] = c
	}

	c.users++

	// When it was used last, for trim. A copy that is not there yet gets its
	// time when it is made.
	now := time.Now()
	_ = os.Chtimes(bare, now, now)

	return c
}

func (r *Reader) leave(bare string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if c := r.copies[bare]; c != nil {
		if c.users--; c.users == 0 {
			delete(r.copies, bare)
		}
	}
}

// storedCopy is a copy on disk.
type storedCopy struct {
	path string
	size int64
	used time.Time
}

// trim removes the copies that were used longest ago until the rest take no
// more than max. They can be fetched again. One that is in use stays, and so
// does the last one used: a repo larger than max would otherwise never be there
// when the same push comes back.
func (r *Reader) trim(ctx context.Context) {
	if r.max <= 0 {
		return
	}

	r.trimming.Lock()
	defer r.trimming.Unlock()

	list, err := stored(r.dir)
	if err != nil {
		r.log.WarnContext(ctx, "could not measure the copies of repos", "error", err)

		return
	}

	var total int64
	for _, c := range list {
		total += c.size
	}

	slices.SortFunc(list, func(a, b storedCopy) int { return a.used.Compare(b.used) })

	for _, c := range list[:max(len(list)-1, 0)] {
		if total <= r.max || r.stopped() {
			return
		}

		removed, removeErr := r.drop(c.path)
		if removeErr != nil {
			r.log.WarnContext(ctx, "could not remove a copy of a repo", "path", c.path, "error", removeErr)
		}

		if removed {
			total -= c.size

			r.log.InfoContext(ctx, "removed the copy of a repo to make room", "path", c.path, "bytes", c.size)
		}
	}
}

func (r *Reader) stopped() bool {
	select {
	case <-r.stop:
		return true
	default:
		return false
	}
}

// drop removes a copy that nothing uses. It is moved away first, so that
// nobody finds half of it.
func (r *Reader) drop(bare string) (bool, error) {
	aside, err := os.MkdirTemp(r.dir, asidePrefix)
	if err != nil {
		return false, err
	}

	r.mu.Lock()

	_, used := r.copies[bare]
	if !used {
		err = os.Rename(bare, filepath.Join(aside, "copy"))
	}
	r.mu.Unlock()

	return !used && err == nil, errors.Join(err, os.RemoveAll(aside))
}

// stored lists the copies below dir. What is removed while it looks is left
// out.
func stored(dir string) ([]storedCopy, error) {
	var list []storedCopy

	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if gone(err) || err == nil && !d.IsDir() {
			return nil
		}

		if err != nil {
			return err
		}

		if filepath.Dir(path) == dir && strings.HasPrefix(d.Name(), asidePrefix) {
			return fs.SkipDir
		}

		// Every bare repo has this file, and no owner's directory does.
		if !hasHead(path) {
			return nil
		}

		info, err := d.Info()
		if gone(err) {
			return fs.SkipDir
		}

		if err != nil {
			return err
		}

		size, err := sizeOf(path)
		if err != nil {
			return err
		}

		list = append(list, storedCopy{path, size, info.ModTime()})

		return fs.SkipDir
	})

	return list, err
}

func hasHead(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, "HEAD"))

	return err == nil && info.Mode().IsRegular()
}

func sizeOf(dir string) (int64, error) {
	var size int64

	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			var info fs.FileInfo
			if info, err = d.Info(); err == nil {
				size += info.Size()
			}
		}

		if gone(err) {
			return nil
		}

		return err
	})

	return size, err
}

func gone(err error) bool { return errors.Is(err, fs.ErrNotExist) }
