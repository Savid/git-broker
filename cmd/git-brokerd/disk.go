package main

import (
	"context"
	"log/slog"
	"syscall"
	"time"
)

const (
	diskEvery = time.Minute
	// diskRemind is how often a warning is repeated while nothing changes.
	diskRemind = time.Hour
	// diskEnough is always enough room: ten waiting pushes of the largest size.
	diskEnough = 2 << 30
)

// diskLow says whether a disk of size bytes is about to be full: under a tenth
// is free, and too little for what git-broker does.
func diskLow(free, size uint64) bool { return free < min(size/10, diskEnough) }

func freeSpace(dir string) (free, size uint64, err error) {
	var s syscall.Statfs_t
	if err = syscall.Statfs(dir, &s); err != nil {
		return 0, 0, err
	}

	block := uint64(s.Bsize) //nolint:gosec // a size, never negative

	return s.Bavail * block, s.Blocks * block, nil
}

// watchDisk warns while the disk that holds dir is nearly full, until ctx ends.
// Once it is full, no event can be saved, and so every request is refused.
func watchDisk(ctx context.Context, log *slog.Logger, dir string, space func(string) (free, size uint64, err error)) {
	ticker := time.NewTicker(diskEvery)
	defer ticker.Stop()

	var warned time.Time

	for {
		free, size, err := space(dir)
		low := err != nil || diskLow(free, size)

		switch {
		case low && time.Since(warned) < diskRemind:
		case err != nil:
			log.WarnContext(ctx, "could not see how full the disk is", "dir", dir, "error", err)
		case low:
			log.WarnContext(ctx, "the disk is nearly full; once it is, git-broker refuses everything", "dir", dir, "free_bytes", free, "size_bytes", size)
		case !warned.IsZero():
			log.InfoContext(ctx, "the disk has room again", "dir", dir, "free_bytes", free)
		}

		if !low {
			warned = time.Time{}
		} else if time.Since(warned) >= diskRemind {
			warned = time.Now()
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
