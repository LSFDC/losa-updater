package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

func TestReplacementDaemonWaitsForStateLock(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest.cfg" {
			fmt.Fprintln(w, "[patch.bin:0:3:3]")
			return
		}
		fmt.Fprint(w, "abc")
	}))
	defer upstream.Close()
	dir := t.TempDir()
	statePath := filepath.Join(dir, "kls.json")
	previous := flock.New(statePath + ".lock")
	if err := previous.Lock(); err != nil {
		t.Fatal(err)
	}
	defer previous.Close()
	client := clientConfig{
		Name: "KLS", PatchURL: upstream.URL, ManifestURL: upstream.URL + "/manifest.cfg",
		Storage: storageConfig{Type: "local", Folder: filepath.Join(dir, "patches")},
	}
	if err := client.prepare(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := syncOptions{action: "sync"}
	if err := startClient(ctx, statePath, client, opts, false); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("expected a concurrent one-shot sync to be refused, got %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- startClient(ctx, statePath, client, opts, true) }()
	select {
	case err := <-done:
		t.Fatalf("replacement daemon stopped while the state was locked: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("replacement wrote state while the lock was held: %v", err)
	}
	if err := previous.Unlock(); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		state, err := readState(statePath)
		return err == nil && len(state.Files) == 1
	})
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("replacement daemon did not stop")
	}
}

func TestExtractRejectsUnexpectedManifestCRC(t *testing.T) {
	const payload = "verified patch contents"
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	entry, err := writer.Create("patch.ini")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(entry, payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(archive.Bytes())
	}))
	defer server.Close()
	base, err := httpURL(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	ctx := context.Background()
	store, err := openStorage(ctx, storageConfig{Type: "local", Folder: folder}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	job := syncJob{
		patchEntry: patchEntry{Name: "patch.ini.iop", CRC: "1", Size: int64(archive.Len()), ExpandedSize: int64(len(payload))},
		Key:        "patch.ini", Extract: true,
	}
	if _, err := downloadJob(ctx, store, base, job, nil); err == nil || !strings.Contains(err.Error(), "differs from manifest CRC32") {
		t.Fatalf("expected manifest CRC mismatch, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(folder, job.Key)); !os.IsNotExist(err) {
		t.Fatalf("unexpected destination file after rejected download: %v", err)
	}
	job.CRC = fmt.Sprintf("%x", crc32.ChecksumIEEE([]byte(payload)))
	if _, err := downloadJob(ctx, store, base, job, nil); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonMirrorsIndependentClients(t *testing.T) {
	var revision atomic.Int32
	var localGets, remoteGets atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/kls/server_patch.cfg", "/lso/server_patch.cfg":
			fmt.Fprintf(w, "[resource/file.bin:%x:3:3]\n", revision.Load())
		case "/kls/resource/file.bin":
			localGets.Add(1)
			switch revision.Load() {
			case 0:
				fmt.Fprint(w, "one")
			case 1:
				// A truncated response must leave the old file in place.
				fmt.Fprint(w, "x")
			default:
				fmt.Fprint(w, "two")
			}
		case "/lso/resource/file.bin":
			remoteGets.Add(1)
			fmt.Fprint(w, "lso")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	t.Setenv("S3_ACCESS_KEY_ID", "test-r2-key")
	t.Setenv("S3_SECRET_ACCESS_KEY", "test-r2-secret")
	t.Setenv("S3_SESSION_TOKEN", "")
	var objectsMu sync.Mutex
	objects := make(map[string][]byte)
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=test-r2-key/") {
			t.Error("request was not signed with S3_ACCESS_KEY_ID")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		objectsMu.Lock()
		defer objectsMu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/bucket/")
		switch {
		case r.Method == "GET" && r.URL.Query().Get("list-type") == "2":
			w.Header().Set("Content-Type", "application/xml")
			io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated>")
			for key, body := range objects {
				if strings.HasPrefix(key, r.URL.Query().Get("prefix")) {
					io.WriteString(w, "<Contents><Key>")
					xml.EscapeText(w, []byte(key))
					fmt.Fprintf(w, "</Key><Size>%d</Size><ETag>&quot;%x&quot;</ETag></Contents>", len(body), md5.Sum(body))
				}
			}
			io.WriteString(w, "</ListBucketResult>")
		case r.Method == "PUT":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			objects[key] = body
			w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(body)))
		case r.Method == "GET":
			if body, ok := objects[key]; ok {
				w.Write(body)
				return
			}
			http.NotFound(w, r)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer s3.Close()
	dir := t.TempDir()
	cfg := configuration{Clients: []clientConfig{
		{Name: "KLS", PatchURL: upstream.URL + "/kls/", ManifestURL: upstream.URL + "/kls/server_patch.cfg",
			Interval: "25ms", Storage: storageConfig{Type: "local", Folder: "patches"}},
		{Name: "LSO", PatchURL: upstream.URL + "/lso/", ManifestURL: upstream.URL + "/lso/server_patch.cfg",
			Interval: "25ms", Storage: storageConfig{Type: "r2", Endpoint: s3.URL, Bucket: "bucket", Prefix: "clients"}},
	}}
	configPath := filepath.Join(dir, "updater.json")
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var daemonErr error
	go func() {
		defer close(done)
		daemonErr = run(ctx, []string{"daemon", "--config", configPath})
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		<-done
		if daemonErr != nil {
			t.Error(daemonErr)
		}
	})
	defer stop()
	localPath := filepath.Join(dir, "patches", "KLS", "resource", "file.bin")
	remoteKey := "clients/LSO/resource/file.bin"
	localBody := func(value string) bool {
		body, _ := os.ReadFile(localPath)
		return string(body) == value
	}
	remoteBody := func() bool {
		objectsMu.Lock()
		defer objectsMu.Unlock()
		return bytes.Equal(objects[remoteKey], []byte("lso"))
	}
	eventually(t, func() bool { return localBody("one") && remoteBody() })
	if err := run(context.Background(), []string{"check", "--config", configPath, "--client", "KLS"}); err != nil {
		t.Fatal(err)
	}

	revision.Store(1)
	eventually(t, func() bool { return localGets.Load() >= 2 })
	if !localBody("one") {
		t.Fatal("failed transfer replaced a valid local file")
	}
	revision.Store(2)
	eventually(t, func() bool { return localBody("two") })
	if err := os.Remove(localPath); err != nil {
		t.Fatal(err)
	}
	objectsMu.Lock()
	delete(objects, remoteKey)
	objectsMu.Unlock()
	eventually(t, func() bool { return localBody("two") && remoteBody() })
	stop()
	localCount, remoteCount := localGets.Load(), remoteGets.Load()
	for _, command := range []string{"check", "sync", "verify-downloads"} {
		if err := run(context.Background(), []string{command, "--config", configPath}); err != nil {
			t.Fatal(err)
		}
	}
	if localGets.Load() != localCount || remoteGets.Load() != remoteCount {
		t.Fatal("an unchanged patch payload was downloaded again")
	}
	if err := os.WriteFile(localPath, []byte("bad"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"verify-downloads", "--config", configPath, "--client", "KLS"}); err == nil {
		t.Fatal("verification missed same-size local corruption")
	}
	upstream.Close()
	s3.Close()
	if err := run(context.Background(), []string{"status", "--config", configPath}); err != nil {
		t.Fatalf("status failed with upstream and storage offline: %v", err)
	}
}

func eventually(t *testing.T, ready func() bool) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatal("condition did not become true")
		}
	}
}

func TestS3MultipartUpload(t *testing.T) {
	t.Setenv("S3_ACCESS_KEY_ID", "test-s3-key")
	t.Setenv("S3_SECRET_ACCESS_KEY", "test-s3-secret")
	t.Setenv("S3_SESSION_TOKEN", "fixture-token")
	t.Setenv("S3_REGION", "ap-southeast-1")
	var parts atomic.Int32
	var uploaded atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.Contains(auth, "Credential=test-s3-key/") || !strings.Contains(auth, "/ap-southeast-1/s3/") ||
			r.Header.Get("X-Amz-Security-Token") != "fixture-token" {
			t.Error("request missing S3 credentials, region, or session token")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path != "/bucket/clients/KLS/full.zip" {
			t.Errorf("unexpected multipart path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		query := r.URL.Query()
		switch {
		case r.Method == "POST" && query.Has("uploads"):
			io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>fixture</UploadId></InitiateMultipartUploadResult>")
		case r.Method == "PUT" && query.Get("uploadId") == "fixture" && query.Has("partNumber"):
			size, err := io.Copy(io.Discard, r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			parts.Add(1)
			uploaded.Add(size)
			w.Header().Set("ETag", fmt.Sprintf(`"part-%s"`, query.Get("partNumber")))
		case r.Method == "POST" && query.Get("uploadId") == "fixture":
			io.WriteString(w, "<CompleteMultipartUploadResult><ETag>&quot;multipart-etag&quot;</ETag></CompleteMultipartUploadResult>")
		default:
			t.Errorf("unexpected multipart request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, err := openStorage(ctx, storageConfig{
		Type: "s3", Bucket: "bucket", Endpoint: server.URL, Prefix: "clients/KLS",
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	file, err := os.Create(filepath.Join(t.TempDir(), "full.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	const size = 33 << 20
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	stamp, err := store.Put(ctx, "full.zip", file, size)
	if err != nil {
		t.Fatal(err)
	}
	if parts.Load() < 2 || uploaded.Load() != size || stamp != (objectStamp{Size: size, Tag: "multipart-etag"}) {
		t.Fatalf("multipart upload parts=%d bytes=%d stamp=%+v", parts.Load(), uploaded.Load(), stamp)
	}
}

func TestExtractDecodesEncryptedINIAndReuploadsLegacyState(t *testing.T) {
	plainINI := []byte("\r\n[common]\r\nitem_cnt = 4\r\n;--------------------------------------------------//\r\n")
	scrambledINI := scrambleINIForTest(plainINI)
	var iniArchive bytes.Buffer
	iniWriter := zip.NewWriter(&iniArchive)
	iniEntry, err := iniWriter.Create("config/sp2_item.ini")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := iniEntry.Write(scrambledINI); err != nil {
		t.Fatal(err)
	}
	if err := iniWriter.Close(); err != nil {
		t.Fatal(err)
	}

	txtPayload := []byte("material\n{\n}\n")
	var txtArchive bytes.Buffer
	txtWriter := zip.NewWriter(&txtArchive)
	txtEntry, err := txtWriter.Create("resource/material/test.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := txtEntry.Write(txtPayload); err != nil {
		t.Fatal(err)
	}
	if err := txtWriter.Close(); err != nil {
		t.Fatal(err)
	}

	var iniHits, txtHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/server_patch.cfg":
			fmt.Fprintf(w, "[config/sp2_item.ini.iop:%x:%d:%d]\n", crc32.ChecksumIEEE(scrambledINI), iniArchive.Len(), len(scrambledINI))
			fmt.Fprintf(w, "[resource/material/test.txt.iop:%x:%d:%d]\n", crc32.ChecksumIEEE(txtPayload), txtArchive.Len(), len(txtPayload))
		case "/config/sp2_item.ini.iop":
			iniHits.Add(1)
			w.Write(iniArchive.Bytes())
		case "/resource/material/test.txt.iop":
			txtHits.Add(1)
			w.Write(txtArchive.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	dir := t.TempDir()
	dest := filepath.Join(dir, "patches")
	statePath := filepath.Join(dir, "kls.json")
	client := clientConfig{
		Name: "KLS", PatchURL: upstream.URL, ManifestURL: upstream.URL + "/server_patch.cfg",
		Mode: "extract", Storage: storageConfig{Type: "local", Folder: dest},
	}
	if err := client.prepare(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Simulate an existing state from before INI decoding existed: both files exist in destination,
	// but config/sp2_item.ini was stored encrypted (INIDecoded: false).
	store, err := openStorage(ctx, client.Storage, true)
	if err != nil {
		t.Fatal(err)
	}
	writeTemp := func(data []byte) *os.File {
		f, err := os.CreateTemp(dir, "seed-*")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(data); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	iniStamp, err := store.Put(ctx, "config/sp2_item.ini", writeTemp(scrambledINI), int64(len(scrambledINI)))
	if err != nil {
		t.Fatal(err)
	}
	txtStamp, err := store.Put(ctx, "resource/material/test.txt", writeTemp(txtPayload), int64(len(txtPayload)))
	if err != nil {
		t.Fatal(err)
	}
	store.Close()

	base, _ := httpURL(upstream.URL)
	legacyState := clientState{
		Signature: stateSignature(client.Storage, base.String(), client.ManifestURL, client.Mode),
		Storage:   client.Storage,
		Mode:      client.Mode,
		Files: map[string]trackedFile{
			"config/sp2_item.ini": {
				Entry: patchEntry{Name: "config/sp2_item.ini.iop", CRC: fmt.Sprintf("%x", crc32.ChecksumIEEE(scrambledINI)), Size: int64(iniArchive.Len()), ExpandedSize: int64(len(scrambledINI))},
				Stamp: iniStamp,
			},
			"resource/material/test.txt": {
				Entry: patchEntry{Name: "resource/material/test.txt.iop", CRC: fmt.Sprintf("%x", crc32.ChecksumIEEE(txtPayload)), Size: int64(txtArchive.Len()), ExpandedSize: int64(len(txtPayload))},
				Stamp: txtStamp,
			},
		},
	}
	if err := saveState(statePath, legacyState); err != nil {
		t.Fatal(err)
	}

	if err := runClient(ctx, client, statePath, syncOptions{action: "sync", quietProgress: true}, logger); err != nil {
		t.Fatal(err)
	}
	if iniHits.Load() != 1 || txtHits.Load() != 0 {
		t.Fatalf("expected only ini to re-sync: iniHits=%d txtHits=%d", iniHits.Load(), txtHits.Load())
	}
	gotINI, err := os.ReadFile(filepath.Join(dest, "config", "sp2_item.ini"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotINI, plainINI) {
		t.Fatalf("extracted INI was not decoded: got %q", gotINI)
	}
	updatedState, err := readState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !updatedState.Files["config/sp2_item.ini"].INIDecoded {
		t.Fatalf("expected INIDecoded=true in updated state")
	}

	// Subsequent cycle should skip both files.
	if err := runClient(ctx, client, statePath, syncOptions{action: "sync", quietProgress: true}, logger); err != nil {
		t.Fatal(err)
	}
	if iniHits.Load() != 1 || txtHits.Load() != 0 {
		t.Fatalf("expected second sync to skip both files: iniHits=%d txtHits=%d", iniHits.Load(), txtHits.Load())
	}
}
