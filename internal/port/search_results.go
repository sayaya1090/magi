package port

import (
	"encoding/json"
	"strconv"
	"strings"
)

// SearchFiles extracts only unambiguous file names in first-hit order. The
// observer and the per-execution read grant must interpret results identically.
func SearchFiles(tool string, content json.RawMessage) []string {
	if len(content) > 65536 {
		return nil
	}
	var rows []string
	if json.Unmarshal(content, &rows) != nil || len(rows) > 64 {
		return nil
	}
	if tool == "glob" {
		return rows
	}
	if tool != "grep" {
		return nil
	}
	var paths []string
	seen := map[string]bool{}
	for _, row := range rows {
		path, rest, ok := strings.Cut(row, ":")
		line, _, hasLine := strings.Cut(rest, ":")
		n, err := strconv.Atoi(line)
		if !ok || path == "" || !hasLine || err != nil || n < 1 {
			return nil
		}
		if !seen[path] {
			paths = append(paths, path)
			seen[path] = true
		}
	}
	return paths
}
