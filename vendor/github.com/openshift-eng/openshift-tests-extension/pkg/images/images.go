// Package images resolves test image pullspecs supplied to an OTE binary.
package images

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

var (
	mu       sync.RWMutex
	mirrors  map[string]string
	filePath string
)

// LocationFor returns the mirror for the original pullspec, or the original
// pullspec when there is no mapping. Call it at test execution time.
func LocationFor(original string) string {
	mu.RLock()
	defer mu.RUnlock()
	if mirror, ok := mirrors[original]; ok {
		return mirror
	}
	return original
}

// LoadMirroredImages loads the original-to-mirror JSON object for this run.
// An empty path clears the mapping; an error leaves the previous mapping intact.
func LoadMirroredImages(path string) error {
	var next map[string]string
	if path != "" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return fmt.Errorf("resolve mirrored images path %q: %w", path, err)
		}
		path = abs
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read mirrored images: %w", err)
		}
		if err := json.Unmarshal(data, &next); err != nil {
			return fmt.Errorf("decode mirrored images %q: %w", path, err)
		}
		if next == nil {
			return fmt.Errorf("decode mirrored images %q: expected a JSON object", path)
		}
		for original, mirror := range next {
			if original == "" || mirror == "" {
				return fmt.Errorf("decode mirrored images %q: original and mirrored pullspecs must not be empty", path)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	mirrors, filePath = next, path
	return nil
}

// MirroredImagesPath returns the absolute path to forward to child test
// processes, or an empty string if no mapping was supplied.
func MirroredImagesPath() string {
	mu.RLock()
	defer mu.RUnlock()
	return filePath
}
