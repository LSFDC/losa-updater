package main

import "strings"

func stripMapPrefix(key string) string {
	first, rest, ok := strings.Cut(key, "/")
	if ok {
		switch strings.ToLower(first) {
		case "_map", "_map_en", "_map_de", "_map_fr", "_map_it", "_map_pl", "_map_tr":
			return rest
		}
	}
	return key
}

func cleanExtractJobs(jobs []syncJob) []syncJob {
	chosen := make(map[string]int, len(jobs))
	priorities := make([]int, len(jobs))
	skip := make([]bool, len(jobs))
	for i := range jobs {
		job := &jobs[i]
		original := job.originalKey()
		job.Key, priorities[i] = kResourcePath(original)
		key := strings.ToLower(job.Key)
		previous, exists := chosen[key]
		if !exists {
			chosen[key] = i
			continue
		}
		prior := jobs[previous].originalKey()
		if strings.EqualFold(prior, original) {
			// Let the regular collision check reject ambiguous raw and packed files.
			continue
		}
		if priorities[i] < priorities[previous] || (priorities[i] == priorities[previous] && original < prior) {
			chosen[key] = i
			skip[previous] = true
		} else {
			skip[i] = true
		}
	}

	clean := jobs[:0]
	for i, job := range jobs {
		if !skip[i] {
			clean = append(clean, job)
		}
	}
	return clean
}

func kResourcePath(original string) (string, int) {
	key := stripMapPrefix(original)
	priority := 0
	if key != original {
		priority = 1
	}

	// These four files are listed at the top level of KResource.zip.
	switch strings.ToLower(key) {
	case "mesh/drop_joker_power_weapon.msh", "mesh/joker_power_weapon_lv1.msh",
		"mesh/joker_power_weapon_lv2.msh", "texture/joker_power_weapon.dds":
		return key, priority
	}
	switch first, _, ok := strings.Cut(key, "/"); {
	case ok && (strings.EqualFold(first, "mesh") || strings.EqualFold(first, "texture")):
		return "resource/" + key, priority + 2
	default:
		return key, priority
	}
}
