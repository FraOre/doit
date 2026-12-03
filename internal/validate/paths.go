package validate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// canonicalizeExisting resolves symlinks for the longest existing prefix
// without creating anything.
func canonicalizeExisting(p string) (string, error) {
	clean := filepath.Clean(p)
	if clean == "" {
		return "", fmt.Errorf("empty path")
	}
	// Find longest existing ancestor.
	cur := clean
	var tail []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// Nothing exists; return clean as-is (still absolute-checked by caller).
			return clean, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
	resolved, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", err
	}
	out := resolved
	for _, t := range tail {
		out = filepath.Join(out, t)
	}
	return filepath.Clean(out), nil
}

func resolveStateRoot(stateArg, invokingDir, repoRoot string) (string, error) {
	var raw string
	if stateArg == "" {
		cfgDir, err := os.UserConfigDir()
		if err != nil || cfgDir == "" {
			return "", fail("state-dir", "cannot determine default state directory")
		}
		raw = filepath.Join(cfgDir, "doit")
	} else if filepath.IsAbs(stateArg) {
		raw = filepath.Clean(stateArg)
	} else {
		return "", fail("state-dir", "must be an absolute path")
	}
	if !filepath.IsAbs(raw) {
		return "", fail("state-dir", "must be an absolute path")
	}
	canon, err := canonicalizeExisting(raw)
	if err != nil {
		return "", fail("state-dir", "cannot resolve state path")
	}
	canon = filepath.Clean(canon)
	repoCanon, err := canonicalizeExisting(repoRoot)
	if err != nil {
		repoCanon = filepath.Clean(repoRoot)
	}
	repoCanon = filepath.Clean(repoCanon)
	if canon == repoCanon {
		return "", fail("state-dir", "must be outside the source repository")
	}
	if strings.HasPrefix(canon, repoCanon+string(filepath.Separator)) {
		return "", fail("state-dir", "must be outside the source repository")
	}
	return canon, nil
}

func resolveInvokingPath(p, invokingDir, field string) (string, error) {
	if p == "" {
		return "", fail(field, "missing required path")
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		if invokingDir == "" {
			return "", fail(field, "cannot resolve relative path")
		}
		abs = filepath.Clean(filepath.Join(invokingDir, p))
	}
	return abs, nil
}
