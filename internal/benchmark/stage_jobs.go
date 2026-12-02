package benchmark

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

var errIncompletePierSubmissionEvidence = errors.New("incomplete benchmark submission evidence")

const (
	submissionDigestFile  = "submission.sha256"
	submissionFailureFile = "submission-error.txt"
	// Pier puts the final line of the collector's stderr in the trial exception message.
	submissionFailurePublished = "RuntimeError: benchmark submission collection failed (see submission-error.txt)"
	// Match the original Python character limit. The display counts runes, including escapes.
	submissionFailureDisplayLimit = 4096
	submissionFailureRedaction    = "[REDACTED]"
	submissionFailurePathMask     = "[PATH]"
)

// walkStageJobFiles calls visit for each non-directory below stage/jobs in lexical
// walk order. Visit errors stop the walk and are returned unchanged; visitors must
// not return fs.SkipDir or fs.SkipAll, which WalkDir treats as control values.
// With ignoreMissing, traversal errors matching os.ErrNotExist (a missing jobs
// root or entries that vanish mid-walk) are skipped; visit errors are never tolerated.
func walkStageJobFiles(stage string, ignoreMissing bool, visit func(path string, entry fs.DirEntry) error) error {
	return filepath.WalkDir(filepath.Join(stage, "jobs"), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if ignoreMissing && errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		return visit(path, entry)
	})
}

// stageJobFiles returns the non-directory paths accepted by match in lexical
// walk order, with the same traversal error handling as walkStageJobFiles.
func stageJobFiles(stage string, ignoreMissing bool, match func(path string, entry fs.DirEntry) bool) ([]string, error) {
	var paths []string
	err := walkStageJobFiles(stage, ignoreMissing, func(path string, entry fs.DirEntry) error {
		if match(path, entry) {
			paths = append(paths, path)
		}
		return nil
	})
	return paths, err
}

func parentDirIs(path, name string) bool {
	return filepath.Base(filepath.Dir(path)) == name
}

func isSubmittedModelPatch(path string, entry fs.DirEntry) bool {
	return entry.Name() == benchmarkModelPatchFile && parentDirIs(path, benchmarkArtifactsDir)
}

func validatePierSubmission(stage string) error {
	patches, err := stageJobFiles(stage, false, func(path string, entry fs.DirEntry) bool {
		return entry.Type().IsRegular() && isSubmittedModelPatch(path, entry)
	})
	if err != nil {
		return fmt.Errorf("find benchmark submission: %w", err)
	}
	if len(patches) != 1 {
		return fmt.Errorf("%w: benchmark submission has %d exported model patches, expected one", errIncompletePierSubmissionEvidence, len(patches))
	}
	patch := patches[0]
	digest := filepath.Join(filepath.Dir(filepath.Dir(patch)), benchmarkAgentDir, submissionDigestFile)
	err = verifySubmissionDigest(patch, digest)
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && pathErr.Path == digest && errors.Is(pathErr, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", errIncompletePierSubmissionEvidence, err)
	}
	return err
}

func verifySubmissionDigest(patch, digest string) error {
	agentEvidence, err := os.ReadFile(digest) // #nosec G304 -- path is under the private trial stage.
	if err != nil {
		return fmt.Errorf("read benchmark submission digest: %w", err)
	}
	exported, err := os.ReadFile(patch) // #nosec G304 -- path is under the private trial stage.
	if err != nil {
		return fmt.Errorf("read benchmark submission patch: %w", err)
	}
	if strings.TrimSpace(string(agentEvidence)) != digestBytes(exported) {
		return fmt.Errorf("benchmark model.patch differs from the collected Git submission")
	}
	return nil
}

// publishedPierSubmissionFailure finds a diagnostic that the trial confirms was published.
func publishedPierSubmissionFailure(stage string) string {
	paths, err := stageJobFiles(stage, true, func(path string, entry fs.DirEntry) bool {
		return entry.Type().IsRegular() && entry.Name() == submissionFailureFile && parentDirIs(path, benchmarkAgentDir)
	})
	if err != nil || len(paths) != 1 {
		return ""
	}
	// A digest in this trial means collection already advanced past writing the diagnostic.
	digest := filepath.Join(filepath.Dir(paths[0]), submissionDigestFile)
	if _, err := os.Lstat(digest); !errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	var trial struct {
		ExceptionInfo struct {
			Message string `json:"exception_message"`
		} `json:"exception_info"`
	}
	result := filepath.Join(filepath.Dir(filepath.Dir(paths[0])), "result.json")
	if err := readStudyJSON(result, &trial); err != nil ||
		!strings.HasSuffix(strings.TrimSpace(trial.ExceptionInfo.Message), submissionFailurePublished) {
		return ""
	}
	return paths[0]
}

// pierSubmissionFailure reads a display excerpt from the sanitized diagnostic.
func pierSubmissionFailure(path string) string {
	file, err := os.Open(path) // #nosec G304 -- regular diagnostic file discovered below the restricted attempt stage.
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	// Allow four bytes per rune plus lookahead for a redaction marker and EOF.
	const readLimit = submissionFailureDisplayLimit*utf8.UTFMax + len(submissionFailureRedaction)
	data, err := io.ReadAll(io.LimitReader(file, int64(readLimit)+1))
	if err != nil {
		return ""
	}
	readTruncated := len(data) > readLimit
	return formatSubmissionFailureExcerpt(strings.TrimSpace(string(data)), readTruncated)
}

func formatSubmissionFailureExcerpt(detail string, truncated bool) string {
	var display strings.Builder
	remaining := submissionFailureDisplayLimit
	truncationOffset := 0
	for detail != "" {
		piece, width, consumed := nextSubmissionFailureDisplayPiece(detail, truncated)
		if consumed == 0 {
			break
		}
		if width > remaining {
			truncated = true
			break
		}
		display.WriteString(piece)
		detail = detail[consumed:]
		remaining -= width
		if remaining > 0 {
			truncationOffset = display.Len()
		}
	}
	if truncated && display.Len() > 0 {
		return display.String()[:truncationOffset] + "…"
	}
	return display.String()
}

// Keep each redaction marker and control-character escape intact at the display boundary.
func nextSubmissionFailureDisplayPiece(detail string, readTruncated bool) (piece string, width, consumed int) {
	for _, marker := range [...]string{submissionFailureRedaction, submissionFailurePathMask} {
		if strings.HasPrefix(detail, marker) {
			return marker, len(marker), len(marker)
		}
		if readTruncated && strings.HasPrefix(marker, detail) {
			return "", 0, 0
		}
	}
	char, size := utf8.DecodeRuneInString(detail)
	if strconv.IsPrint(char) {
		return string(char), 1, size
	}
	quoted := strconv.QuoteRune(char)
	escaped := quoted[1 : len(quoted)-1]
	return escaped, len(escaped), size
}

func isDispatchRecord(path string, entry fs.DirEntry) bool {
	return parentDirIs(path, dispatchEvidenceDir) && filepath.Ext(path) == ".json" &&
		!isDispatchPreflightEvidence(entry.Name())
}
