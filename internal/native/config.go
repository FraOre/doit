package native

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/FraOre/doit/internal/codex"
	"github.com/FraOre/doit/internal/opencode"
	"github.com/FraOre/doit/internal/validate"
)

// OpenCodeConfig maps approved validation inputs to the OpenCode developer
// profile. Wrapper args, extras, model, reasoning and child environment come
// verbatim from the approved configuration; entry identity comes from the
// pinned fingerprint.
func OpenCodeConfig(res *validate.Result) (opencode.Config, error) {
	if res == nil {
		return opencode.Config{}, fmt.Errorf("native: validation result is required")
	}
	cfg := res.Config.Developer
	if len(cfg.Argv) == 0 {
		return opencode.Config{}, fmt.Errorf("native: developer argv is empty")
	}
	return opencode.Config{
		EntryPath:   res.DevPath,
		EntrySHA256: res.DevSHA256,
		WrapperArgs: append([]string{}, cfg.Argv[1:]...),
		CliArgs:     append([]string{}, cfg.CliArgs...),
		Model:       cfg.Model,
		Reasoning:   cfg.Reasoning,
		InheritEnv:  append([]string{}, cfg.InheritEnv...),
		Env:         cloneEnv(cfg.Env),
	}, nil
}

// CodexConfig maps approved validation inputs to the Codex reviewer/lead
// profile.
func CodexConfig(res *validate.Result) (codex.Config, error) {
	if res == nil {
		return codex.Config{}, fmt.Errorf("native: validation result is required")
	}
	cfg := res.Config.Reviewer
	if len(cfg.Argv) == 0 {
		return codex.Config{}, fmt.Errorf("native: reviewer argv is empty")
	}
	return codex.Config{
		EntryPath:   res.RevPath,
		EntrySHA256: res.RevSHA256,
		WrapperArgs: append([]string{}, cfg.Argv[1:]...),
		CliArgs:     append([]string{}, cfg.CliArgs...),
		Model:       cfg.Model,
		Reasoning:   cfg.Reasoning,
		InheritEnv:  append([]string{}, cfg.InheritEnv...),
		Env:         cloneEnv(cfg.Env),
	}, nil
}

func cloneEnv(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// CheckApprovalDrift rechecks the approved entry executable fingerprints
// before any paid launch. Any mismatch fails closed before inference.
func CheckApprovalDrift(res *validate.Result) error {
	if res == nil {
		return fmt.Errorf("native: validation result is required")
	}
	file, err := os.Open(res.ConfigPath)
	if err != nil {
		return fmt.Errorf("native: config approval drift: %w", err)
	}
	hash := sha256.New()
	_, err = io.Copy(hash, io.LimitReader(file, 256<<10+1))
	file.Close()
	if err != nil || hex.EncodeToString(hash.Sum(nil)) != res.ConfigSHA256 {
		return fmt.Errorf("native: config approval drift: file fingerprint mismatch")
	}
	if err := codex.VerifyIdentity(res.GitPath, res.GitSHA256); err != nil {
		return fmt.Errorf("native: git approval drift: %w", err)
	}
	if len(res.GatePaths) != len(res.GateSHA256) {
		return fmt.Errorf("native: gate fingerprint mismatch")
	}
	if err := opencode.VerifyIdentity(res.DevPath, res.DevSHA256); err != nil {
		return fmt.Errorf("native: developer approval drift: %v", err)
	}
	if err := codex.VerifyIdentity(res.RevPath, res.RevSHA256); err != nil {
		return fmt.Errorf("native: reviewer approval drift: %v", err)
	}
	for i := range res.GatePaths {
		if strings.TrimSpace(res.GatePaths[i]) == "" {
			return fmt.Errorf("native: gate executable path is empty")
		}
		if err := codex.VerifyIdentity(res.GatePaths[i], res.GateSHA256[i]); err != nil {
			// Reuse the codex identity check (same SHA-256 file check) for
			// gate executables; the message names the gate.
			return fmt.Errorf("native: gate %d approval drift: %v", i, err)
		}
	}
	return nil
}
