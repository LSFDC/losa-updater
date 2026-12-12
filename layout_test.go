package main

import (
	"context"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestCleanExtractLayout(t *testing.T) {
	names := []string{
		"_map/resource/animation/shared.ani.iop",
		"resource/animation/shared.ani.iop",
		"_map/resource/mesh/human_face_4.msh.iop",
		"config/config/sp2_channeling_normal.ini.iop",
		"config/sp2_channeling_normal.ini.iop",
		"xml/xml/briefingwnd.xml.iop",
		"mesh/mirwarrior_body.msh.iop",
		"texture/mirwarrior_body01.dds.iop",
		"texture/joker_power_weapon.dds.iop",
		"mesh/joker_power_weapon_lv1.msh.iop",
		"_map/resource/texture/hero.dds.iop",
		"texture/hero.dds.iop",
	}
	entries := make([]patchEntry, 0, len(names))
	for _, name := range names {
		entries = append(entries, patchEntry{Name: name, CRC: name, Size: 20, ExpandedSize: 30})
	}
	expected := map[string]string{
		"resource/animation/shared.ani":           names[1],
		"resource/mesh/human_face_4.msh":          names[2],
		"config/config/sp2_channeling_normal.ini": names[3],
		"config/sp2_channeling_normal.ini":        names[4],
		"xml/xml/briefingwnd.xml":                 names[5],
		"resource/mesh/mirwarrior_body.msh":       names[6],
		"resource/texture/mirwarrior_body01.dds":  names[7],
		"texture/joker_power_weapon.dds":          names[8],
		"mesh/joker_power_weapon_lv1.msh":         names[9],
		"resource/texture/hero.dds":               names[10],
	}
	c := clientConfig{Mode: "extract", Layout: "clean", Storage: storageConfig{Type: "r2"}}
	jobs, err := c.jobs(entries)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string)
	for _, job := range jobs {
		got[job.Key] = job.Name
	}
	if !maps.Equal(got, expected) {
		t.Fatalf("clean layout produced %v, want %v", got, expected)
	}
}

func TestCleanLayoutVerifiesLegacyStateAfterAliasRemoval(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "patches")
	if err := os.MkdirAll(filepath.Join(dest, "resource", "mesh"), 0755); err != nil {
		t.Fatal(err)
	}
	key := "resource/mesh/example.msh"
	file := filepath.Join(dest, filepath.FromSlash(key))
	if err := os.WriteFile(file, []byte("abc"), 0644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	client := clientConfig{
		Name: "KLS", Region: "korea", Mode: "extract", Layout: "clean",
		Storage: storageConfig{Type: "local", Folder: dest},
	}
	if err := client.prepare(); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "kls.json")
	record := trackedFile{
		Stamp: localStamp(info),
		Hash:  "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
	}
	if err := saveState(statePath, clientState{
		Storage: client.Storage,
		Files:   map[string]trackedFile{key: record, "_map/" + key: record, "mesh/example.msh": record},
	}); err != nil {
		t.Fatal(err)
	}
	if err := runClient(context.Background(), client, statePath, syncOptions{action: "verify"}, slog.Default()); err != nil {
		t.Fatal(err)
	}
}
