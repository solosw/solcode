package changegraph

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/sergi/go-diff/diffmatchpatch"
)

const MaxDescriptionRunes = 30

type FileChange struct {
	SessionID   string
	ToolName    string
	Path        string
	Description string
	Before      string
	After       string
}

func ValidateDescription(description string) (string, error) {
	description = strings.TrimSpace(description)
	if utf8.RuneCountInString(description) > MaxDescriptionRunes {
		return "", fmt.Errorf("desc must be at most %d Chinese characters", MaxDescriptionRunes)
	}
	return description, nil
}

// Language labels are file metadata. CodeGraph indexes symbols independently.
var languageByExtension = map[string]string{
	".go": "go", ".py": "python", ".pyw": "python", ".pyi": "python",
	".js": "javascript", ".jsx": "javascript", ".mjs": "javascript", ".cjs": "javascript",
	".ts": "typescript", ".tsx": "typescript", ".mts": "typescript", ".cts": "typescript",
	".java": "java", ".c": "c", ".h": "c", ".cpp": "cpp", ".cc": "cpp", ".cxx": "cpp",
	".hpp": "cpp", ".hh": "cpp", ".hxx": "cpp", ".rs": "rust", ".cs": "c_sharp",
	".php": "php", ".phtml": "php", ".vue": "vue", ".rb": "ruby", ".kt": "kotlin",
	".swift": "swift", ".sh": "bash", ".lua": "lua", ".gd": "gdscript", ".dart": "dart",
	".md": "markdown", ".markdown": "markdown", ".json": "json", ".jsonl": "json",
	".yaml": "yaml", ".yml": "yaml", ".toml": "toml", ".html": "html", ".css": "css",
	".xml": "xml", ".sql": "sql",
}

// RecordFileChange records a successful described edit without waiting for the
// asynchronous CodeGraph index, which may still describe an earlier version.
func (s *Store) RecordFileChange(ctx context.Context, change FileChange) error {
	description, err := ValidateDescription(change.Description)
	if err != nil || description == "" || change.Before == change.After {
		return err
	}
	path := filepath.ToSlash(strings.TrimSpace(change.Path))
	if path == "" {
		return nil
	}
	return s.Record(ctx, Change{
		SessionID:    change.SessionID,
		ToolName:     change.ToolName,
		Path:         path,
		Language:     languageByExtension[strings.ToLower(filepath.Ext(path))],
		Description:  description,
		ChangedLines: formatRanges(changedLineRanges(change.Before, change.After)),
	})
}

type lineRange struct{ start, end int }

// Report locations in the edited file, or the old file for a pure deletion.
func changedLineRanges(before, after string) []lineRange {
	dmp := diffmatchpatch.New()
	// Each rune represents one line. Counting them avoids rebuilding both
	// versions of the file just to count newlines.
	oldLines, newLines, _ := dmp.DiffLinesToRunes(before, after)
	var deleted, inserted []lineRange
	beforeLine, afterLine := 1, 1
	for _, diff := range dmp.DiffMainRunes(oldLines, newLines, false) {
		count := utf8.RuneCountInString(diff.Text)
		switch diff.Type {
		case diffmatchpatch.DiffEqual:
			beforeLine += count
			afterLine += count
		case diffmatchpatch.DiffDelete:
			deleted = append(deleted, lineRange{beforeLine, beforeLine + count - 1})
			beforeLine += count
		case diffmatchpatch.DiffInsert:
			inserted = append(inserted, lineRange{afterLine, afterLine + count - 1})
			afterLine += count
		}
	}
	if len(inserted) == 0 {
		return deleted
	}
	return inserted
}

func formatRanges(ranges []lineRange) string {
	parts := make([]string, 0, len(ranges))
	for _, r := range ranges {
		if r.start == r.end {
			parts = append(parts, fmt.Sprint(r.start))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", r.start, r.end))
		}
	}
	return strings.Join(parts, ",")
}
