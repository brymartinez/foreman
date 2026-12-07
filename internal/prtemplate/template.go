// Package prtemplate locates a repository's default pull request template.
package prtemplate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Read returns the first nonblank default template in GitHub lookup order.
func Read(root string) (string, error) {
	if root == "" {
		return "", nil
	}
	for _, dir := range []string{".github", ".", "docs"} {
		for _, name := range []string{"pull_request_template.md", "PULL_REQUEST_TEMPLATE.md"} {
			path := filepath.Join(root, dir, name)
			info, err := os.Stat(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return "", err
			}
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("pull request template %s: not a regular file", path)
			}
			text, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(string(text)) != "" {
				return string(text), nil
			}
		}
	}
	return "", nil
}
