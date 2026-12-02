package main

import (
	"crypto/sha1"
	"encoding/base64"
	"os"
)

// Small file helpers keep the tests readable; they live in a test-only file so
// the production binary carries no filesystem convenience wrappers.

func readFile(path string) ([]byte, error) { return os.ReadFile(path) }

func writeFile(path string, data []byte) error { return os.WriteFile(path, data, 0o600) }

func base64Decode(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }

func base64Std(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func sha1Sum(b []byte) []byte {
	sum := sha1.Sum(b)
	return sum[:]
}
