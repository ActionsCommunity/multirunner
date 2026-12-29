//go:build !linux && !darwin

package config

import "os"

func openSeccompProfile(path string) (*os.File, error) {
	return os.Open(path)
}
