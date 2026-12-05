package native

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteInitFileConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "doit.local.json")
	start := make(chan struct{})
	results := make(chan error, 16)
	for range cap(results) {
		go func() {
			<-start
			results <- WriteInitFile(path)
		}()
	}
	close(start)
	written := 0
	for range cap(results) {
		err := <-results
		if err == nil {
			written++
		} else if !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("unexpected create error: %v", err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil || written != 1 || !bytes.Equal(got, Template()) {
		t.Fatalf("concurrent init produced %d successful writes and valid contents=%t: %v", written, bytes.Equal(got, Template()), err)
	}
}
