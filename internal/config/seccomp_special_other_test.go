//go:build !linux

package config

import "testing"

func specialSeccompPath(t *testing.T) string {
	t.Helper()
	return ""
}
