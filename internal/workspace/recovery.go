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
)

// CheckRecoveredApprovedTip inspects the anchored files-format ref without
// launching a process. It is called under the state-root writer lock.
func CheckRecoveredApprovedTip(runDir, sourceRoot, expected string) error {
	store, err := recoveredStore(runDir, sourceRoot)
	if err != nil {
		return err
	}
	return store.CheckApprovedTip(expected)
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
