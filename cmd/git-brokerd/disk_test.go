package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDiskLow(t *testing.T) {
	t.Parallel()

	const gb = 1 << 30

	for name, tc := range map[string]struct {
		free, size uint64
		want       bool
	}{
		"a large disk with 3 GB left":    {3 * gb, 1000 * gb, false},
		"a large disk with 1 GB left":    {1 * gb, 1000 * gb, true},
		"a small disk that is half full": {gb / 2, 1 * gb, false},
		"a small disk that is full":      {gb / 20, 1 * gb, true},
	} {
		if got := diskLow(tc.free, tc.size); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}

	if free, size, err := freeSpace(t.TempDir()); err != nil || size == 0 || free > size {
		t.Errorf("this disk has %d of %d bytes free, %v", free, size, err)
	}
}

// It warns when it starts to matter and once an hour after that, not every
// minute, and says when it is over.
func TestWatchDisk(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer

		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Hour)
		defer cancel()

		start := time.Now()

		watchDisk(ctx, slog.New(slog.NewTextHandler(&out, nil)), "data", func(string) (free, size uint64, err error) {
			if hours := time.Since(start).Hours(); hours > 0.5 && hours < 2.75 {
				return 1, 100, nil
			}

			return 50, 100, nil
		})

		if warned, over := strings.Count(out.String(), "nearly full"), strings.Count(out.String(), "room again"); warned != 3 || over != 1 {
			t.Errorf("warned %d times, and said %d times that it was over:\n%s", warned, over, &out)
		}
	})
}
