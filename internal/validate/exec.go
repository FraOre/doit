package validate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func hashBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// envMap parses KEY=VALUE pairs without mutating the process environment.
func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if i := strings.Index(kv, "="); i >= 0 {
			m[kv[:i]] = kv[i+1:]
		}
	}
	return m
}

func effectivePATH(parent map[string]string, overrides map[string]string, field string) (string, error) {
	final := parent["PATH"]
	if v, ok := overrides["PATH"]; ok {
		final = v
	}
	if final == "" {
		return "", fail(field, "PATH must not be empty")
	}
	if strings.Contains(final, "\x00") {
		return "", fail(field, "PATH must not contain NUL")
	}
	parts := strings.Split(final, ":")
	for _, p := range parts {
		if p == "" {
			return "", fail(field, "PATH must not contain empty components")
		}
		if !filepath.IsAbs(p) {
			return "", fail(field, "PATH must contain only absolute components")
		}
	}
	return final, nil
}

// resolveExecutable resolves a basename via pathDirs or validates an absolute path.
func resolveExecutable(argv0, pathValue, field string) (string, error) {
	if strings.Contains(argv0, "\x00") {
		return "", fail(field, "must not contain NUL")
	}
	if strings.Contains(argv0, "/") {
		if !filepath.IsAbs(argv0) {
			return "", fail(field, "must be an absolute path or a basename")
		}
		clean := filepath.Clean(argv0)
		fi, err := os.Stat(clean)
		if err != nil {
			return "", fail(field, "executable not found")
		}
		if fi.IsDir() {
			return "", fail(field, "executable must not be a directory")
		}
		if fi.Mode().Perm()&0o111 == 0 {
			return "", fail(field, "executable must have an execute bit")
		}
		if canon, err := filepath.EvalSymlinks(clean); err == nil {
			clean = filepath.Clean(canon)
		}
		return clean, nil
	}
	if argv0 == "" {
		return "", fail(field, "executable must be nonempty")
	}
	dirs := strings.Split(pathValue, ":")
	for _, d := range dirs {
		cand := filepath.Join(d, argv0)
		fi, err := os.Stat(cand)
		if err != nil {
			continue
		}
		if fi.IsDir() {
			continue
		}
		if fi.Mode().Perm()&0o111 == 0 {
			continue
		}
		if canon, err := filepath.EvalSymlinks(cand); err == nil {
			cand = filepath.Clean(canon)
		} else {
			cand = filepath.Clean(cand)
		}
		return cand, nil
	}
	return "", fail(field, fmt.Sprintf("executable %q not found in PATH", argv0))
}

type fingerprints struct {
	gitPath  string
	gitHash  string
	devPath  string
	devHash  string
	revPath  string
	revHash  string
	gatePath []string
	gateHash []string
}

func fingerprintAll(cfg Config, plan Plan, parent map[string]string) (fingerprints, error) {
	var fp fingerprints
	// Git uses the parent PATH only.
	gitPATH, err := effectivePATH(parent, nil, "PATH")
	if err != nil {
		return fp, err
	}
	gp, err := resolveExecutable("git", gitPATH, "git")
	if err != nil {
		return fp, err
	}
	gh, err := hashFile(gp)
	if err != nil {
		return fp, fail("git", "cannot hash executable")
	}
	fp.gitPath, fp.gitHash = gp, gh
	// Developer child.
	devPATH, err := effectivePATH(parent, cfg.Developer.Env, "developer PATH")
	if err != nil {
		return fp, err
	}
	dp, err := resolveExecutable(cfg.Developer.Argv[0], devPATH, "developer.argv[0]")
	if err != nil {
		return fp, err
	}
	dh, err := hashFile(dp)
	if err != nil {
		return fp, fail("developer.argv[0]", "cannot hash executable")
	}
	fp.devPath, fp.devHash = dp, dh
	// Reviewer child.
	revPATH, err := effectivePATH(parent, cfg.Reviewer.Env, "reviewer PATH")
	if err != nil {
		return fp, err
	}
	rp, err := resolveExecutable(cfg.Reviewer.Argv[0], revPATH, "reviewer.argv[0]")
	if err != nil {
		return fp, err
	}
	rh, err := hashFile(rp)
	if err != nil {
		return fp, fail("reviewer.argv[0]", "cannot hash executable")
	}
	fp.revPath, fp.revHash = rp, rh
	// Verification child (single PATH for all gates).
	verPATH, err := effectivePATH(parent, cfg.Verification.Env, "verification PATH")
	if err != nil {
		return fp, err
	}
	for ti, t := range plan.Tasks {
		for gi, g := range t.Verification {
			field := fmt.Sprintf("tasks[%d].verification[%d].argv[0]", ti, gi)
			p, err := resolveExecutable(g.Argv[0], verPATH, field)
			if err != nil {
				return fp, err
			}
			h, err := hashFile(p)
			if err != nil {
				return fp, fail(field, "cannot hash executable")
			}
			fp.gatePath = append(fp.gatePath, p)
			fp.gateHash = append(fp.gateHash, h)
		}
	}
	return fp, nil
}

// approvalDigest builds the SHA-256 digest with NUL separators and a final NUL.
func approvalDigest(repoRoot, baseCommit, planHash, configPath, configHash, stateRoot string, fp fingerprints) string {
	fields := []string{
		"doit-approval-v1",
		repoRoot,
		baseCommit,
		planHash,
		configPath,
		configHash,
		stateRoot,
		fp.gitPath,
		fp.gitHash,
		fp.devPath,
		fp.devHash,
		fp.revPath,
		fp.revHash,
	}
	for i := range fp.gatePath {
		fields = append(fields, fp.gatePath[i], fp.gateHash[i])
	}
	h := sha256.New()
	for _, f := range fields {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
