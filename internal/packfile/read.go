// Package packfile reads small, digest-pinned membership assets.
package packfile

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
)

const (
	maxSize = 64 << 10
	// MaxIDBytes leaves room for the extension in a 128-byte file name.
	MaxIDBytes = 123
	// DigestLen counts hex characters in a SHA-256 pin.
	DigestLen = sha256.Size * 2
)

// ErrDigestMismatch distinguishes a changed file from a failed read.
var ErrDigestMismatch = errors.New("packfile: digest mismatch")

var errFileSize = errors.New("packfile: invalid file size")

// ReadPinned reads a regular JSON asset directly under root and verifies its raw
// bytes against a lowercase hexadecimal SHA-256 digest. Symlinks are rejected.
func ReadPinned(root *os.Root, name, digest string) ([]byte, error) {
	id, ok := strings.CutSuffix(name, ".json")
	if root == nil || !ok || !ValidID(id) || !ValidDigest(digest) {
		return nil, errors.New("packfile: invalid root, name, or digest")
	}
	data, err := readFile(root, name)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != digest {
		return nil, ErrDigestMismatch
	}
	return data, nil
}

// ReadRegular reads one small regular file directly under root. Symlinks,
// directories and files replaced during the read are rejected.
func ReadRegular(root *os.Root, name string) ([]byte, error) {
	if root == nil || !ValidID(name) {
		return nil, errors.New("packfile: invalid root or name")
	}
	return readFile(root, name)
}

// ValidID checks the portable identifier before appending the file extension.
func ValidID(name string) bool {
	if len(name) == 0 || len(name) > MaxIDBytes || strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
		return false
	}
	if !asciiAlnum(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if c := name[i]; !asciiAlnum(c) && strings.IndexByte("._-", c) < 0 {
			return false
		}
	}
	return true
}

func asciiAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// ValidDigest accepts the canonical lowercase encoding of a SHA-256 pin.
func ValidDigest(digest string) bool {
	if len(digest) != DigestLen {
		return false
	}
	for i := range len(digest) {
		if strings.IndexByte("0123456789abcdef", digest[i]) < 0 {
			return false
		}
	}
	return true
}

func readFile(root *os.Root, name string) (data []byte, err error) {
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New("packfile: expected a regular file")
	}
	file, err := openFile(root, name)
	if err != nil {
		return nil, errors.New("packfile: cannot open file")
	}
	defer func() {
		if file.Close() != nil && err == nil {
			data, err = nil, errors.New("packfile: cannot close file")
		}
	}()

	data, err = readRegularFile(file, before)
	if err != nil {
		return nil, err
	}
	after, err := root.Lstat(name)
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return nil, errors.New("packfile: file changed")
	}
	return data, nil
}

func readRegularFile(file *os.File, before os.FileInfo) ([]byte, error) {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return nil, errors.New("packfile: cannot verify regular file")
	}
	if info.Size() < 1 || info.Size() > maxSize {
		return nil, errFileSize
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSize+1))
	if err != nil {
		return nil, errors.New("packfile: cannot read file")
	}
	if len(data) < 1 || len(data) > maxSize {
		return nil, errFileSize
	}
	return data, nil
}
