package main

import (
	"fmt"
	"log/slog"
	"strings"
	"time"
)

type syncProgress struct {
	started     time.Time
	total       int
	updated     int
	failed      int
	totalBytes  float64
	syncedBytes float64
}

func newSyncProgress(jobs []syncJob) syncProgress {
	progress := syncProgress{started: time.Now(), total: len(jobs)}
	for _, job := range jobs {
		progress.totalBytes += float64(job.Size)
	}
	return progress
}

func (p syncProgress) log(logger *slog.Logger, message string) {
	const width = 16
	attempted := p.updated + p.failed
	tenths := 1000 * int64(attempted) / int64(p.total)
	filled := width * attempted / p.total
	bar := strings.Repeat("#", filled) + strings.Repeat("-", width-filled)
	logger.Info(message,
		"progress", fmt.Sprintf("[%s] %.1f%%", bar, float64(tenths)/10),
		"attempted", attempted, "total", p.total, "updated", p.updated, "failed", p.failed,
		"remaining", p.total-attempted, "synced_source_size", formatByteSize(p.syncedBytes),
		"elapsed", time.Since(p.started).Round(time.Millisecond))
}

func formatByteSize(size float64) string {
	if size < 1024 {
		return fmt.Sprintf("%.0f B", size)
	}
	size /= 1024
	for _, unit := range []string{"KiB", "MiB", "GiB", "TiB", "PiB"} {
		if size < 1024 {
			return fmt.Sprintf("%.1f %s", size, unit)
		}
		size /= 1024
	}
	return fmt.Sprintf("%.1f EiB", size)
}
