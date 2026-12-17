package config

import (
	"path/filepath"
	"syscall"
	"testing"
)

func specialSeccompPath(t *testing.T) string {
	t.Helper()
	fifo := filepath.Join(t.TempDir(), "profile.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	return fifo
}
