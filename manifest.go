package main

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
)

type patchEntry struct {
	Name         string `json:"filename"`
	CRC          string `json:"crc"`
	Size         int64  `json:"size"`
	ExpandedSize int64  `json:"uncompressedSize"`
}

func safePath(name string) bool {
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, "/") ||
		path.Clean(name) != name || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\:\x00\r\n") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.TrimRight(part, ". ") != part {
			return false
		}
	}
	return true
}

func parseManifest(input io.Reader) ([]patchEntry, error) {
	entries := make([]patchEntry, 0)
	seen := make(map[string]struct{})
	scanner := bufio.NewScanner(input)
	for line := 1; scanner.Scan(); line++ {
		value := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\ufeff"))
		if value == "" || strings.HasPrefix(value, "#") || strings.HasPrefix(value, ";") {
			continue
		}
		if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
			value = value[1 : len(value)-1]
		}
		parts := strings.Split(value, ":")
		if len(parts) != 3 && len(parts) != 4 {
			return nil, fmt.Errorf("manifest line %d: expected filename:crc:size[:uncompressed_size]", line)
		}
		name := strings.ReplaceAll(strings.TrimSpace(parts[0]), "\\", "/")
		if !safePath(name) {
			return nil, fmt.Errorf("manifest line %d: invalid path %q", line, name)
		}
		key := strings.ToLower(name)
		if _, ok := seen[key]; ok {
			return nil, fmt.Errorf("manifest line %d: duplicate path %q", line, name)
		}
		seen[key] = struct{}{}
		crc, crcErr := strconv.ParseUint(strings.TrimSpace(parts[1]), 16, 32)
		size, sizeErr := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 63)
		expanded := size
		var expandedErr error
		if len(parts) == 4 {
			expanded, expandedErr = strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 63)
		}
		if crcErr != nil || sizeErr != nil || expandedErr != nil || size < 0 || expanded < 0 || size == 1<<63-1 {
			return nil, fmt.Errorf("manifest line %d: invalid checksum or size", line)
		}
		entries = append(entries, patchEntry{name, strconv.FormatUint(crc, 16), size, expanded})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("manifest contains no files")
	}
	return entries, nil
}

func parseINI(input io.Reader) (map[string]map[string]string, error) {
	sections := make(map[string]map[string]string)
	var section map[string]string
	scanner := bufio.NewScanner(input)
	for scanner.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			name := strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			if sections[name] == nil {
				sections[name] = make(map[string]string)
			}
			section = sections[name]
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if ok && section != nil {
			section[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
		}
	}
	return sections, scanner.Err()
}

func compileGlobs(patterns []string) []*regexp.Regexp {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		pattern = regexp.QuoteMeta(strings.ToLower(pattern))
		pattern = strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(pattern)
		compiled = append(compiled, regexp.MustCompile("^"+pattern+"$"))
	}
	return compiled
}

func matchesAny(patterns []*regexp.Regexp, name string) bool {
	for _, pattern := range patterns {
		if pattern.MatchString(name) {
			return true
		}
	}
	return false
}

func expandExtensions(patterns []string) []string {
	var result []string
	for _, pattern := range patterns {
		pattern = strings.TrimPrefix(strings.ToLower(pattern), ".")
		if choices, suffix, ok := strings.Cut(strings.TrimPrefix(pattern, "{"), "}"); ok && strings.HasPrefix(pattern, "{") {
			for _, choice := range strings.Split(choices, "|") {
				result = append(result, "."+choice+suffix)
			}
			continue
		}
		result = append(result, "."+pattern)
	}
	return result
}
