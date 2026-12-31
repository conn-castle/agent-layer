package sync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// decodeJSONObject decodes exactly one JSON object, keeping numbers verbatim so
// user values survive a rewrite.
func decodeJSONObject(data []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, errors.New("top-level JSON value must be an object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("trailing data after JSON value")
	}
	return object, nil
}

// readJSONObjectFile reads user-owned JSON for merging. A missing or blank file
// holds no state and yields an empty object. Symlinks, special files, and
// invalid content fail before any write. name identifies the file in errors.
func readJSONObjectFile(sys system, path, name string) (map[string]any, error) {
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat %s %s: %w", name, path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file, not a symlink or special file: %s", name, path)
	}
	data, err := sys.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s %s: %w", name, path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	object, err := decodeJSONObject(data)
	if err != nil {
		return nil, fmt.Errorf("decode %s %s: %w", name, path, err)
	}
	return object, nil
}
