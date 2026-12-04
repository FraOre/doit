package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestIntegrateAndCorrectStaleCandidate(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	s, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := s.PrepareDevAt(ctx, "alpha", "one", fx.head, fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(stale, "a.ignored"), "candidate\n")
	sh(t, stale, "add", "-f", "a.ignored")
	candidate, _, err := s.SealAt(ctx, "alpha", "one", fx.head, "source", "source", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.PrepareDevAt(ctx, "beta", "one", fx.head, fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(other, "other.txt"), "other\n")
	tip, _, err := s.SealAt(ctx, "beta", "one", fx.head, "source", "other", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Publish(ctx, "beta", "source", fx.head, tip, fx.head, fx.parentEnv); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckDevAt(ctx, "alpha", "one", fx.head, fx.parentEnv); err != nil {
		t.Fatal(err)
	}
	integrated, noChange, err := s.Integrate(ctx, "alpha", "source", "integrated", fx.head, candidate, tip, "integrated", fx.parentEnv)
	if err != nil || noChange {
		t.Fatalf("integrate: %s %v %v", integrated, noChange, err)
	}
	correction, err := s.PrepareCorrection(ctx, "alpha", "two", tip, integrated, fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(stale, "a.ignored")); err != nil {
		t.Fatal(err)
	}
	resealed, noChange, err := s.SealAt(ctx, "alpha", "two", tip, "corrected", "corrected", fx.parentEnv)
	if err != nil || noChange {
		t.Fatalf("seal correction: %v %v", noChange, err)
	}
	got := sh(t, s.storePath, "show", resealed+":a.ignored")
	if got != "candidate\n" {
		t.Fatalf("ignored candidate content: %q", got)
	}
	if _, err := s.PrepareCorrection(ctx, "alpha", "two", tip, integrated, fx.parentEnv); err == nil {
		t.Fatal("reused correction path")
	}
	if correction == stale {
		t.Fatal("correction reused old checkout")
	}
}

func TestIntegrationNoChange(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	s, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PrepareDevAt(ctx, "alpha", "one", fx.head, fx.parentEnv); err != nil {
		t.Fatal(err)
	}
	candidate, _, err := s.SealAt(ctx, "alpha", "one", fx.head, "source", "empty", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	got, noChange, err := s.Integrate(ctx, "alpha", "source", "integrated", fx.head, candidate, fx.head, "empty", fx.parentEnv)
	if err != nil || !noChange || got != fx.head {
		t.Fatalf("no change: %s %v %v", got, noChange, err)
	}
	if _, _, err := s.Integrate(ctx, "alpha", "source", "integrated", fx.head, candidate, fx.head, "empty", fx.parentEnv); err == nil {
		t.Fatal("overwrote integration anchor")
	}
}

func TestIntegrationConflict(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	s, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.PrepareDevAt(ctx, "alpha", "one", fx.head, fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.PrepareDevAt(ctx, "beta", "one", fx.head, fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(a, "f.txt"), "alpha\n")
	writeFile(t, filepath.Join(b, "f.txt"), "beta\n")
	ca, _, err := s.SealAt(ctx, "alpha", "one", fx.head, "source", "alpha", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	cb, _, err := s.SealAt(ctx, "beta", "one", fx.head, "source", "beta", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Publish(ctx, "beta", "source", fx.head, cb, fx.head, fx.parentEnv); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Integrate(ctx, "alpha", "source", "integrated", fx.head, ca, cb, "integrated", fx.parentEnv); !errors.Is(err, ErrIntegrationConflict) {
		t.Fatalf("expected conflict: %v", err)
	}
}
