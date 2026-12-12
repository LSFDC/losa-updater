package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestSyncProgressCountsOnlySuccessfulFiles(t *testing.T) {
	for _, tc := range []struct {
		name    string
		updated int
		failed  int
		want    string
	}{
		{"all failed", 0, 2, `progress="[----------------] 0.0%" attempted=2 total=2 updated=0 failed=2 pending=2`},
		{"one failed", 1, 1, `progress="[########--------] 50.0%" attempted=2 total=2 updated=1 failed=1 pending=1`},
		{"all synced", 2, 0, `progress="[################] 100.0%" attempted=2 total=2 updated=2 failed=0 pending=0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&log, nil))
			progress := syncProgress{started: time.Now(), total: 2, updated: tc.updated, failed: tc.failed}
			progress.log(context.Background(), logger, slog.LevelInfo, "sync progress")
			if !strings.Contains(log.String(), tc.want) {
				t.Fatalf("wanted %s in %s", tc.want, log.String())
			}
		})
	}
}
