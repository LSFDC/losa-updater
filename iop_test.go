package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestIOPWithMalformedCentralDirectory(t *testing.T) {
	const name = "sample.dds"
	const payload = "test patch data"
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	entry, err := archive.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	directory := bytes.Index(data, []byte("PK\x01\x02"))
	if directory < 0 {
		t.Fatal("fixture is missing its central directory")
	}
	// The Korean patch CDN uses oversized lengths in both headers, leaving
	// the actual filename and payload at their original offsets.
	binary.LittleEndian.PutUint16(data[26:], 20)
	binary.LittleEndian.PutUint16(data[28:], 9)
	binary.LittleEndian.PutUint16(data[directory+28:], 20)
	binary.LittleEndian.PutUint16(data[directory+30:], 20)
	if _, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err == nil {
		t.Fatal("fixture was accepted by the standard ZIP reader")
	}
	dir := t.TempDir()
	inputPath := filepath.Join(dir, name+".iop")
	if err := os.WriteFile(inputPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	input, err := os.Open(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	decoded, err := decodeIOP(context.Background(), input, name+".iop", nil, output, maxIOPExpansion)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(output.Name())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != payload || decoded.Name != name {
		t.Fatalf("decoded %q as %q", got, decoded.Name)
	}
}

func TestLegacyManifestIOP(t *testing.T) {
	if _, err := os.Stat("oldjs"); os.IsNotExist(err) {
		t.Skip("legacy JavaScript fixtures are absent")
	}
	input, err := os.Open("oldjs/server_patch.cfg.iop")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.Create(filepath.Join(t.TempDir(), "decoded.cfg"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	entry, err := decodeIOP(context.Background(), input, "server_patch.cfg.iop", nil, output, maxManifestBytes)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(output.Name())
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("oldjs/server_patch.cfg")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Name != "server_patch.cfg" || !bytes.Equal(got, want) {
		t.Fatalf("decoded manifest differs from fixture (%+v)", entry)
	}
	entries, err := parseManifest(bytes.NewReader(got))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 77747 {
		t.Fatalf("got %d entries", len(entries))
	}
	for _, mode := range []string{"mirror", "extract"} {
		c := clientConfig{Mode: mode, Storage: storageConfig{Type: "local"}}
		if _, err := c.jobs(entries); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
}

func scrambleINIForTest(plain []byte) []byte {
	out := make([]byte, len(plain))
	n := len(plain)
	for i, b := range plain {
		out[i] = b ^ iniXORTable[i%len(iniXORTable)] ^ iniXORTable[(n-i)%len(iniXORTable)]
	}
	return out
}

func TestDecodeINIBytes(t *testing.T) {
	plain := []byte("\r\n[common]\r\nitem_cnt = 4\r\n;--------------------------------------------------//\r\n")
	scrambled := scrambleINIForTest(plain)
	if iniControlByteCount(scrambled) == 0 {
		t.Fatalf("expected scrambled INI to contain control bytes")
	}
	got, ok := decodeINIBytes(scrambled)
	if !ok || !bytes.Equal(got, plain) {
		t.Fatalf("decodeINIBytes failed: ok=%v got=%q", ok, got)
	}
	unchanged, ok := decodeINIBytes(plain)
	if ok || !bytes.Equal(unchanged, plain) {
		t.Fatalf("expected plain INI to remain unchanged: ok=%v", ok)
	}
}
