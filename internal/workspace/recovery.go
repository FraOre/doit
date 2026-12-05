package workspace

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/FraOre/doit/internal/process"
)

// CheckRecoveredApprovedTip inspects the anchored files-format ref without
// launching a process. It is called under the state-root writer lock.
func CheckRecoveredApprovedTip(runDir, sourceRoot, expected string) error {
	store, err := recoveredStore(runDir, sourceRoot)
	if err != nil {
		return err
	}
	if err := store.CheckApprovedTip(expected); err != nil {
		return err
	}
	return store.checkRecoveredCommit(expected)
}

// CheckRecoveredBase verifies the pinned base ref and its object.
func CheckRecoveredBase(runDir, sourceRoot, base string) error {
	store, err := recoveredStore(runDir, sourceRoot)
	if err != nil {
		return err
	}
	if err := store.checkRecoveredRef(BaseRef, base); err != nil {
		return err
	}
	return store.checkRecoveredCommit(base)
}

// ReopenStore reopens the existing private store using accepted path,
// ownership and ref checks without spawning a subprocess. It performs
// filesystem-only validation while fenced; Git verification of checkout
// contents happens later through the existing workspace helpers once the
// root fence clears.
func ReopenStore(runDir, sourceRoot, gitExe, baseCommit string) (*Store, error) {
	if runDir == "" || !filepath.IsAbs(runDir) {
		return nil, fmt.Errorf("workspace: run directory must be an absolute path")
	}
	canonRun, err := canonicalize(runDir)
	if err != nil {
		return nil, fmt.Errorf("workspace: cannot resolve run directory: %v", err)
	}
	if canonRun != filepath.Clean(runDir) {
		return nil, fmt.Errorf("workspace: recovered run path contains a redirect")
	}
	canonSrc, err := canonicalize(sourceRoot)
	if err != nil {
		return nil, fmt.Errorf("workspace: cannot resolve source root: %v", err)
	}
	runID, err := os.Lstat(canonRun)
	if err != nil || !runID.IsDir() {
		return nil, fmt.Errorf("workspace: recovered run directory is unavailable")
	}
	storePath := filepath.Join(canonRun, storeDirName)
	storeID, err := os.Lstat(storePath)
	if err != nil || !storeID.IsDir() {
		return nil, fmt.Errorf("workspace: recovered private store is unavailable")
	}
	if gitExe == "" || !filepath.IsAbs(gitExe) {
		return nil, fmt.Errorf("workspace: pinned git executable is required")
	}
	if err := checkCommitID(baseCommit); err != nil {
		return nil, fmt.Errorf("workspace: base commit is not an object ID")
	}
	return &Store{
		gitExe: gitExe, sourceRoot: canonSrc, baseCommit: baseCommit,
		runDir: canonRun, storePath: storePath,
		runner: process.New(), maxOutput: defaultMaxOutput,
		runID: runID, storeID: storeID,
	}, nil
}

// CheckRecoveredCandidate checks the private anchor and corresponding commit
// without launching a new process while the root is fenced.
func CheckRecoveredCandidate(runDir, sourceRoot, taskID, attempt, candidate string) error {
	if err := checkSlug(taskID); err != nil {
		return err
	}
	if err := checkAttempt(attempt); err != nil {
		return err
	}
	if err := checkCommitID(candidate); err != nil {
		return err
	}
	store, err := recoveredStore(runDir, sourceRoot)
	if err != nil {
		return err
	}
	ref := CandidateRef(taskID, attempt)
	if err := store.checkRecoveredRef(ref, candidate); err != nil {
		return err
	}
	return store.checkRecoveredCommit(candidate)
}

// VerifyRecoveredWorkspace proves that a recorded developer workspace is the
// canonical task checkout owned by this private store. It reads filesystem
// metadata only and never starts Git.
func VerifyRecoveredWorkspace(runDir, sourceRoot, taskID, generation, recordedPath string) error {
	expected, _, err := recoverDeveloperPath(runDir, sourceRoot, taskID, generation, false)
	if err != nil {
		return err
	}
	if recordedPath != expected {
		return fmt.Errorf("workspace: recorded workspace path differs from the expected task path")
	}
	return nil
}

// RecoverDeveloperCreation checks the only path an interrupted creation can
// own. If absent, the private store must have no registration for it. If
// present, both the Git ownership metadata and detached HEAD must match.
func RecoverDeveloperCreation(runDir, sourceRoot, taskID, generation, parent string) (string, bool, error) {
	path, gitDir, err := recoverDeveloperPath(runDir, sourceRoot, taskID, generation, true)
	if err != nil || gitDir == "" {
		return path, false, err
	}
	if err := verifyRecoveredHead(gitDir, parent); err != nil {
		return "", false, err
	}
	return path, true, nil
}

// VerifyRecoveredReview proves the stable review checkout binding without
// starting Git. It leaves the working tree and index untouched.
func VerifyRecoveredReview(runDir, sourceRoot, taskID, candidate string) error {
	if err := checkSlug(taskID); err != nil {
		return err
	}
	store, err := recoveredStore(runDir, sourceRoot)
	if err != nil {
		return err
	}
	_, gitDir, err := store.recoverWorktreePath(store.ReviewPath(taskID), false)
	if err != nil {
		return err
	}
	return verifyRecoveredHead(gitDir, candidate)
}

// VerifyRecoveredVerification proves ownership of the exact old gate checkout.
func VerifyRecoveredVerification(runDir, sourceRoot, taskID, checkout, candidate string) error {
	return verifyRecoveredVerification(runDir, sourceRoot, taskID, checkout, candidate, false)
}

// VerifyRecoveredVerificationSetup also accepts a checkout that was never
// created, provided no worktree registration could belong to it.
func VerifyRecoveredVerificationSetup(runDir, sourceRoot, taskID, checkout, candidate string) error {
	return verifyRecoveredVerification(runDir, sourceRoot, taskID, checkout, candidate, true)
}

func verifyRecoveredVerification(runDir, sourceRoot, taskID, checkout, candidate string, allowAbsent bool) error {
	if err := checkSlug(taskID); err != nil {
		return err
	}
	if err := checkAttempt(checkout); err != nil {
		return err
	}
	store, err := recoveredStore(runDir, sourceRoot)
	if err != nil {
		return err
	}
	_, gitDir, err := store.recoverWorktreePath(store.VerifyPath(taskID, checkout), allowAbsent)
	if err != nil || gitDir == "" {
		return err
	}
	return verifyRecoveredHead(gitDir, candidate)
}

func verifyRecoveredHead(gitDir, expected string) error {
	headPath := filepath.Join(gitDir, "HEAD")
	info, err := os.Lstat(headPath)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("workspace: recovered checkout has no regular HEAD")
	}
	head, err := os.ReadFile(headPath)
	if err != nil || strings.TrimSpace(string(head)) != expected {
		return fmt.Errorf("workspace: recovered checkout has an unexpected HEAD")
	}
	return checkOperationState(gitDir)
}

func recoverDeveloperPath(runDir, sourceRoot, taskID, generation string, allowAbsent bool) (string, string, error) {
	if err := checkSlug(taskID); err != nil {
		return "", "", err
	}
	if generation != "" {
		if err := checkAttempt(generation); err != nil {
			return "", "", err
		}
	}
	store, err := recoveredStore(runDir, sourceRoot)
	if err != nil {
		return "", "", err
	}
	return store.recoverWorktreePath(store.DevPathAt(taskID, generation), allowAbsent)
}

func (s *Store) recoverWorktreePath(expected string, allowAbsent bool) (string, string, error) {
	parent := filepath.Dir(expected)
	if canonParent, err := canonicalize(parent); err == nil {
		if canonParent != parent {
			return "", "", fmt.Errorf("workspace: task workspace parent contains a redirect")
		}
	} else if !os.IsNotExist(err) {
		return "", "", fmt.Errorf("workspace: cannot resolve task workspace parent: %w", err)
	}
	if fi, err := os.Lstat(expected); allowAbsent && os.IsNotExist(err) {
		// A partially created task directory is safe only when it is a real
		// directory and no registered worktree points at the absent checkout.
		if pfi, perr := os.Lstat(parent); perr == nil && !pfi.IsDir() {
			return "", "", fmt.Errorf("workspace: task workspace parent is not a directory")
		} else if perr != nil && !os.IsNotExist(perr) {
			return "", "", fmt.Errorf("workspace: cannot inspect task workspace parent: %w", perr)
		}
		return expected, "", s.noRecoveredWorktreeFor(expected)
	} else if err != nil || !fi.IsDir() {
		return "", "", fmt.Errorf("workspace: recorded workspace is missing or not a directory")
	}
	canon, err := canonicalize(expected)
	if err != nil || canon != expected {
		return "", "", fmt.Errorf("workspace: recorded workspace path contains a redirect")
	}
	gitDir, err := s.linkedGitDir(canon)
	return expected, gitDir, err
}

func (s *Store) noRecoveredWorktreeFor(expected string) error {
	adminRoot := filepath.Join(s.storePath, "worktrees")
	info, err := os.Lstat(adminRoot)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return fmt.Errorf("workspace: worktree registration directory is ambiguous")
	}
	entries, err := os.ReadDir(adminRoot)
	if err != nil {
		return fmt.Errorf("workspace: cannot inspect worktree registrations: %w", err)
	}
	target := filepath.Join(expected, ".git")
	for _, entry := range entries {
		if !entry.IsDir() {
			return fmt.Errorf("workspace: unexpected worktree registration entry is ambiguous")
		}
		path := filepath.Join(adminRoot, entry.Name(), "gitdir")
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("workspace: incomplete worktree registration is ambiguous")
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("workspace: incomplete worktree registration is ambiguous")
		}
		value := strings.TrimRight(string(data), "\r\n")
		if value == "" {
			return fmt.Errorf("workspace: incomplete worktree registration is ambiguous")
		}
		if !filepath.IsAbs(value) {
			value = filepath.Dir(path) + string(filepath.Separator) + value
		}
		// The absent checkout cannot have a resolvable .git leaf. An
		// unresolved backlink is itself ambiguous, including one through an
		// alias. Keep it for inspection instead of treating it as unrelated.
		if resolved, resolveErr := filepath.EvalSymlinks(value); resolveErr != nil || resolved == target {
			return fmt.Errorf("workspace: incomplete worktree registration is ambiguous")
		}
	}
	return nil
}

func recoveredStore(runDir, sourceRoot string) (*Store, error) {
	canon, err := canonicalize(runDir)
	if err != nil {
		return nil, err
	}
	if canon != runDir {
		return nil, fmt.Errorf("workspace: recovered run path contains a redirect")
	}
	runID, err := os.Lstat(runDir)
	if err != nil || !runID.IsDir() {
		return nil, fmt.Errorf("workspace: recovered run directory is unavailable")
	}
	storePath := filepath.Join(runDir, storeDirName)
	storeID, err := os.Lstat(storePath)
	if err != nil || !storeID.IsDir() {
		return nil, fmt.Errorf("workspace: recovered private store is unavailable")
	}
	return &Store{runDir: runDir, runID: runID, sourceRoot: sourceRoot, storePath: storePath, storeID: storeID}, nil
}

func (s *Store) checkRecoveredCommit(id string) error {
	dir := filepath.Join(s.storePath, "objects", id[:2])
	if err := s.preflightDestination(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, id[2:])
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		// In particular, a no-change candidate may reuse the fetched base.
		return s.checkRecoveredPackedObject(id)
	}
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("workspace: recovered commit object is missing or unreadable")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	reader, err := zlib.NewReader(file)
	if err != nil {
		return err
	}
	defer reader.Close()
	// Candidate commit headers and the approved subject fit within this bound.
	const maxCommit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(reader, maxCommit+1))
	if err != nil || len(raw) > maxCommit || !bytes.HasPrefix(raw, []byte("commit ")) {
		return fmt.Errorf("workspace: recovered commit object has invalid content")
	}
	digest := recoveredObjectHash(len(id) / 2)
	_, _ = digest.Write(raw)
	if hex.EncodeToString(digest.Sum(nil)) != id {
		return fmt.Errorf("workspace: recovered commit object differs from the anchored identity")
	}
	return nil
}

func (s *Store) checkRecoveredPackedObject(id string) error {
	dir := filepath.Join(s.storePath, "objects", "pack")
	if err := s.preflightDestination(dir); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	oid, err := hex.DecodeString(id)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		stem, ok := strings.CutSuffix(entry.Name(), ".idx")
		digestID, named := strings.CutPrefix(stem, "pack-")
		if !ok || !named || len(digestID) != len(id) || !isHexID(digestID) || !entry.Type().IsRegular() {
			continue
		}
		if packedObjectExists(filepath.Join(dir, stem), oid, digestID) {
			return nil
		}
	}
	return fmt.Errorf("workspace: recovered commit object is missing from the private store")
}

// Git's version 2 pack index groups sorted object IDs by first byte.
// Verify both files' contents against their Git checksums. The pack digest
// also binds the index to the pack. Git already verified the candidate's type
// before the transaction, and recovery cannot spawn Git under the fence.
func packedObjectExists(stem string, oid []byte, digestID string) bool {
	index, err := os.Open(stem + ".idx")
	if err != nil {
		return false
	}
	defer index.Close()
	const namesAt = 8 + 4*256
	var header [namesAt]byte
	if _, err := io.ReadFull(index, header[:]); err != nil || string(header[:8]) != "\xfftOc\x00\x00\x00\x02" {
		return false
	}
	fanout := func(first int) int64 {
		return int64(binary.BigEndian.Uint32(header[8+4*first:]))
	}
	low, high := int64(0), fanout(int(oid[0]))
	if oid[0] > 0 {
		low = fanout(int(oid[0]) - 1)
	}
	count := fanout(255)
	info, err := index.Stat()
	width := int64(len(oid))
	if err != nil || high <= low || high > count || info.Size() < namesAt+count*(width+8)+2*width {
		return false
	}
	var name [sha256.Size]byte
	readName := func(i int) bool {
		_, err := index.ReadAt(name[:width], int64(namesAt)+(low+int64(i))*width)
		return err == nil
	}
	pos := sort.Search(int(high-low), func(i int) bool {
		return readName(i) && bytes.Compare(name[:width], oid) >= 0
	})
	if int64(pos) >= high-low || !readName(pos) || !bytes.Equal(name[:width], oid) {
		return false
	}
	digest := name[:width]
	if _, err := index.ReadAt(digest, info.Size()-2*width); err != nil || hex.EncodeToString(digest) != digestID {
		return false
	}
	var indexChecksum [sha256.Size]byte
	indexContentSize := info.Size() - width
	if _, err := index.ReadAt(indexChecksum[:width], indexContentSize); err != nil ||
		!matchesRecoveryChecksum(index, indexContentSize, indexChecksum[:width]) {
		return false
	}
	path := stem + ".pack"
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 12+width {
		return false
	}
	pack, err := os.Open(path)
	if err != nil {
		return false
	}
	defer pack.Close()
	var packHeader [12]byte
	if _, err := io.ReadFull(pack, packHeader[:]); err != nil || string(packHeader[:4]) != "PACK" ||
		int64(binary.BigEndian.Uint32(packHeader[8:])) != count {
		return false
	}
	packContentSize := info.Size() - width
	_, err = pack.ReadAt(digest, packContentSize)
	return err == nil && hex.EncodeToString(digest) == digestID &&
		matchesRecoveryChecksum(pack, packContentSize, digest)
}

func matchesRecoveryChecksum(file *os.File, size int64, expected []byte) bool {
	digest := recoveredObjectHash(len(expected))
	_, err := io.CopyN(digest, io.NewSectionReader(file, 0, size), size)
	return err == nil && bytes.Equal(digest.Sum(nil), expected)
}

func recoveredObjectHash(width int) hash.Hash {
	if width == sha256.Size {
		return sha256.New()
	}
	return sha1.New()
}
