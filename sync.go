package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

type trackedFile struct {
	Entry      patchEntry  `json:"entry"`
	Stamp      objectStamp `json:"destination"`
	Hash       string      `json:"sha256"`
	INIDecoded bool        `json:"ini_decoded,omitempty"`
}

type clientState struct {
	Signature string                 `json:"signature"`
	Storage   storageConfig          `json:"storage"`
	Mode      string                 `json:"mode"`
	Files     map[string]trackedFile `json:"files"`

	checkpoint time.Time
}

func stateSignature(values ...any) string {
	data, _ := json.Marshal(values)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readState(filename string) (clientState, error) {
	state := clientState{Files: make(map[string]trackedFile)}
	f, err := os.Open(filename)
	if os.IsNotExist(err) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	defer f.Close()
	if err := json.NewDecoder(f).Decode(&state); err != nil {
		return state, fmt.Errorf("read state %s: %w", filename, err)
	}
	if state.Files == nil {
		return state, fmt.Errorf("state %s is missing its files map", filename)
	}
	for key := range state.Files {
		if !safePath(key) || !filepath.IsLocal(filepath.FromSlash(key)) {
			return state, fmt.Errorf("state contains an invalid destination path %q", key)
		}
	}
	info, err := f.Stat()
	if err != nil {
		return state, err
	}
	state.checkpoint = info.ModTime()
	return state, nil
}

func saveState(filename string, state clientState) error {
	f, err := os.CreateTemp(filepath.Dir(filename), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(state)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filename)
}

type syncJob struct {
	patchEntry
	Key     string
	Extract bool
}

func (c clientConfig) jobs(entries []patchEntry) ([]syncJob, error) {
	jobs := make([]syncJob, 0, len(entries))
	preferred := make(map[string]int)
	include, exclude := compileGlobs(c.Include), compileGlobs(c.Exclude)
	for _, entry := range entries {
		name := entry.Name
		lowerName := strings.ToLower(name)
		if (len(include) > 0 && !matchesAny(include, lowerName)) || matchesAny(exclude, lowerName) {
			continue
		}
		if len(c.extensions) > 0 {
			matches := false
			for _, extension := range c.extensions {
				matches = matches || strings.HasSuffix(lowerName, extension)
			}
			if !matches {
				continue
			}
		}
		job := syncJob{patchEntry: entry, Key: name, Extract: c.Mode == "extract" && strings.HasSuffix(lowerName, ".iop")}
		if job.Extract {
			job.Key = stripMapPrefix(job.originalKey())
		}
		preferred[strings.ToLower(job.Key)]++
		jobs = append(jobs, job)
	}
	if c.Layout == "clean" {
		jobs = cleanExtractJobs(jobs)
	} else {
		for i := range jobs {
			job := &jobs[i]
			// Preserve map directories when flattening would overwrite a different entry.
			if job.Extract && preferred[strings.ToLower(job.Key)] > 1 {
				job.Key = job.originalKey()
			}
		}
	}
	keys := make(map[string]string, len(jobs))
	for _, job := range jobs {
		if !safePath(job.Key) || !filepath.IsLocal(filepath.FromSlash(job.Key)) {
			return nil, fmt.Errorf("invalid destination path %q", job.Key)
		}
		lower := strings.ToLower(job.Key)
		if other, exists := keys[lower]; exists {
			return nil, fmt.Errorf("%q and %q both map to %q; use include or exclude to select one", other, job.Name, job.Key)
		}
		keys[lower] = job.Name
	}
	if c.Storage.Type == "local" {
		for key := range keys {
			for dir := path.Dir(key); dir != "."; dir = path.Dir(dir) {
				if _, exists := keys[dir]; exists {
					return nil, fmt.Errorf("%q is both a file and a directory in the destination", dir)
				}
			}
		}
	}
	return jobs, nil
}

func (job syncJob) originalKey() string {
	if job.Extract {
		return job.Name[:len(job.Name)-4]
	}
	return job.Name
}

func downloadJob(ctx context.Context, store storage, base *url.URL, job syncJob, passwords []string) (trackedFile, error) {
	f, err := remoteFile(ctx, resourceURL(base, job.Name), job.Size)
	if err != nil {
		return trackedFile{}, err
	}
	defer f.cleanup()
	info, err := f.Stat()
	if err != nil {
		return trackedFile{}, err
	}
	if info.Size() != job.Size {
		return trackedFile{}, fmt.Errorf("downloaded %d bytes, expected %d", info.Size(), job.Size)
	}
	var output = f.File
	size := job.Size
	if job.Extract {
		unpacked, err := newTemporaryFile()
		if err != nil {
			return trackedFile{}, err
		}
		defer unpacked.cleanup()
		limit := int64(maxIOPExpansion)
		if job.ExpandedSize > 0 {
			limit = job.ExpandedSize
		}
		entry, err := decodeIOP(ctx, f.File, job.Name, passwords, unpacked.File, limit)
		if err != nil {
			return trackedFile{}, err
		}
		if job.ExpandedSize > 0 && job.ExpandedSize != entry.Size {
			return trackedFile{}, fmt.Errorf("expanded to %d bytes, expected %d", entry.Size, job.ExpandedSize)
		}
		if job.CRC != "0" && strconv.FormatUint(uint64(entry.CRC), 16) != job.CRC {
			return trackedFile{}, fmt.Errorf("extracted CRC32 %08x differs from manifest CRC32 %s", entry.CRC, job.CRC)
		}
		if isINIPath(job.Key) {
			if err := decodeINIFile(unpacked.File, entry.Size); err != nil {
				return trackedFile{}, err
			}
		}
		output, size = unpacked.File, entry.Size
	}
	if _, err := output.Seek(0, io.SeekStart); err != nil {
		return trackedFile{}, err
	}
	sum, err := contentHash(ctx, output)
	if err != nil {
		return trackedFile{}, err
	}
	if _, err := output.Seek(0, io.SeekStart); err != nil {
		return trackedFile{}, err
	}
	stamp, err := store.Put(ctx, job.Key, output, size)
	if err != nil {
		return trackedFile{}, err
	}
	return trackedFile{Entry: job.patchEntry, Stamp: stamp, Hash: sum, INIDecoded: job.Extract && isINIPath(job.Key)}, nil
}

func contentHash(ctx context.Context, input io.Reader) (string, error) {
	hash := sha256.New()
	if _, err := io.Copy(hash, contextReader{ctx, input}); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

type syncOptions struct {
	action        string
	max           int
	quietProgress bool
}

func runClient(ctx context.Context, c clientConfig, statePath string, opts syncOptions, logger *slog.Logger) error {
	state, err := readState(statePath)
	if err != nil {
		return err
	}
	if c.Layout == "clean" {
		for key := range state.Files {
			if canonical, _ := kResourcePath(key); canonical != key {
				delete(state.Files, key)
			}
		}
	}
	if opts.action == "status" {
		if state.checkpoint.IsZero() {
			logger.Info("no sync checkpoint yet", "saved_files", 0)
		} else {
			logger.Info("saved sync status", "saved_files", len(state.Files), "last_checkpoint", state.checkpoint)
		}
		return nil
	}
	cycleCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	initial := opts.action == "sync" && len(state.Files) == 0
	if opts.action == "check" || initial {
		logger.Info("checking for upstream updates", "saved_files", len(state.Files))
	}
	store, err := openStorage(cycleCtx, c.Storage, opts.action == "sync")
	if err != nil {
		return fmt.Errorf("open destination: %w", err)
	}
	defer store.Close()
	if opts.action == "verify" {
		if len(state.Files) > 0 && state.Storage != c.Storage {
			return fmt.Errorf("state belongs to a different destination")
		}
		return verifyStorage(ctx, c.timeout, store, state, logger)
	}
	base, manifest, entries, err := c.discover(cycleCtx)
	if err != nil {
		return err
	}
	jobs, err := c.jobs(entries)
	if err != nil {
		return err
	}

	signature := stateSignature(c.Storage, base.String(), manifest, c.Mode)
	if state.Signature != signature {
		state = clientState{Signature: signature, Storage: c.Storage, Mode: c.Mode, Files: make(map[string]trackedFile)}
	}
	keys := make([]string, 0, len(jobs))
	for _, job := range jobs {
		keys = append(keys, job.Key)
	}
	if opts.action == "check" || initial {
		logger.Info("checking destination inventory", "selected", len(jobs))
	}
	inventory, err := store.Inventory(cycleCtx, keys)
	if err != nil {
		return fmt.Errorf("list destination: %w", err)
	}
	pending := make([]syncJob, 0)
	changed, missing := 0, 0
	for _, job := range jobs {
		record, tracked := state.Files[job.Key]
		current, exists := inventory[job.Key]
		needsINIDecode := job.Extract && isINIPath(job.Key)
		if tracked && exists && current == record.Stamp && record.Entry == job.patchEntry && (!needsINIDecode || record.INIDecoded) {
			continue
		}
		if exists {
			changed++
		} else {
			missing++
		}
		pending = append(pending, job)
	}
	count := len(pending)
	if opts.max > 0 && count > opts.max {
		pending = pending[:opts.max]
	}
	logger.Info("patch status", "manifest_files", len(entries), "selected", len(jobs),
		"unchanged", len(jobs)-count, "changed", changed, "missing", missing, "pending", count, "scheduled", len(pending))
	if opts.action == "check" || len(pending) == 0 {
		return nil
	}
	return applyJobs(ctx, c, store, base, statePath, state, pending, logger, opts.quietProgress)
}

type jobResult struct {
	job  syncJob
	file trackedFile
	err  error
}

func applyJobs(ctx context.Context, c clientConfig, store storage, base *url.URL, statePath string, state clientState, jobs []syncJob, logger *slog.Logger, quietProgress bool) error {
	parallel := min(c.Parallel, len(jobs))
	progress := newSyncProgress(jobs)
	message := "sync started"
	if len(state.Files) == 0 {
		message = "initial sync started"
	}
	logger.Info(message, "files", progress.total, "source_size", formatByteSize(progress.totalBytes),
		"workers", parallel, "storage", c.Storage.Type, "mode", c.Mode)

	jobsQueue := make(chan syncJob)
	results := make(chan jobResult)
	var workers sync.WaitGroup
	for range parallel {
		workers.Go(func() {
			for job := range jobsQueue {
				fileCtx, cancel := context.WithTimeout(ctx, c.timeout)
				file, err := downloadJob(fileCtx, store, base, job, c.passwords)
				cancel()
				results <- jobResult{job, file, err}
			}
		})
	}
	go func() {
		defer close(jobsQueue)
		for _, job := range jobs {
			select {
			case <-ctx.Done():
				return
			case jobsQueue <- job:
			}
		}
	}()
	go func() {
		workers.Wait()
		close(results)
	}()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	var firstErr, stateErr error
	lastSaved := progress.started
	dirty := false
collect:
	for {
		var result jobResult
		select {
		case <-ticker.C:
			if dirty && time.Since(lastSaved) >= time.Minute {
				stateErr = saveState(statePath, state)
				dirty = stateErr != nil
				lastSaved = time.Now()
			}
			if !quietProgress {
				progress.log(ctx, logger, slog.LevelInfo, "sync progress")
			}
			continue
		case next, ok := <-results:
			if !ok {
				break collect
			}
			result = next
		}
		if result.err != nil {
			progress.failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", result.job.Name, result.err)
			}
			if progress.failed <= 10 && ctx.Err() == nil {
				logger.Warn("file sync failed", "file", result.job.Name, "error", result.err)
			}
			continue
		}
		state.Files[result.job.Key] = result.file
		progress.updated++
		progress.syncedBytes += float64(result.job.Size)
		dirty = true
	}
	if dirty {
		stateErr = saveState(statePath, state)
	}
	switch {
	case ctx.Err() != nil && progress.updated < progress.total:
		progress.log(ctx, logger, slog.LevelInfo, "sync interrupted")
	case progress.failed > 0:
		progress.log(ctx, logger, slog.LevelWarn, "sync finished with failed files")
	default:
		progress.log(ctx, logger, slog.LevelInfo, "sync finished")
	}
	if progress.failed > 0 {
		firstErr = fmt.Errorf("%d file(s) failed, first failure: %w", progress.failed, firstErr)
	}
	return errors.Join(ctx.Err(), firstErr, stateErr)
}

func verifyStorage(ctx context.Context, timeout time.Duration, store storage, state clientState, logger *slog.Logger) error {
	if len(state.Files) == 0 {
		return fmt.Errorf("no synchronized files in state")
	}
	keys := make([]string, 0, len(state.Files))
	for key := range state.Files {
		keys = append(keys, key)
	}
	listCtx, cancel := context.WithTimeout(ctx, timeout)
	inventory, err := store.Inventory(listCtx, keys)
	cancel()
	if err != nil {
		return err
	}
	valid, invalid, missing := 0, 0, 0
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		stamp, exists := inventory[key]
		if !exists {
			missing++
			continue
		}
		record := state.Files[key]
		if stamp.Size != record.Stamp.Size {
			invalid++
			continue
		}
		fileCtx, cancel := context.WithTimeout(ctx, timeout)
		f, err := store.Open(fileCtx, key)
		var sum string
		if err == nil {
			sum, err = contentHash(fileCtx, f)
			f.Close()
		}
		cancel()
		if err != nil {
			return fmt.Errorf("verify %s: %w", key, err)
		}
		if sum == record.Hash {
			valid++
		} else {
			invalid++
		}
	}
	logger.Info("verification finished", "valid", valid, "invalid", invalid, "missing", missing)
	if invalid != 0 || missing != 0 {
		return fmt.Errorf("verification found %d invalid and %d missing files", invalid, missing)
	}
	return nil
}

func startClient(ctx context.Context, statePath string, c clientConfig, opts syncOptions, daemon bool) error {
	logger := slog.Default().With("client", c.Name)
	if opts.action == "sync" {
		lock := flock.New(statePath + ".lock")
		defer lock.Close()
		locked, err := lock.TryLock()
		if err != nil {
			return err
		}
		if !locked {
			if !daemon {
				return fmt.Errorf("client %s is already running with state %s", c.Name, statePath)
			}
			logger.Info("waiting for state lock", "state", statePath)
			if _, err := lock.TryLockContext(ctx, time.Second); err != nil {
				if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
					return nil
				}
				return err
			}
			logger.Info("state lock acquired", "state", statePath)
		}
	}
	if daemon {
		logger.Info("sync daemon started", "poll_interval", c.poll, "storage", c.Storage.Type, "mode", c.Mode)
	}
	for {
		err := runClient(ctx, c, statePath, opts, logger)
		if !daemon {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			logger.Error("sync cycle failed", "error", err, "retry_in", c.poll)
		}
		timer := time.NewTimer(c.poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}
