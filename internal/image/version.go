package image

import (
	"encoding/binary"
	"io"
	"os"
	"regexp"
)

var raucVersion = regexp.MustCompile(`(?m)^version=([\w.+~-]+)\r?$`)

// BundleVersion returns the version in a RAUC bundle, or an empty text for files without one. A
// bundle in the verity format ends with a signature that contains the manifest as plain text, and
// the size of that signature in the last 8 bytes.
func BundleVersion(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	end, err := f.Seek(-8, io.SeekEnd)
	if err != nil {
		return "", nil // Shorter than any bundle
	}
	var size uint64
	if err := binary.Read(f, binary.BigEndian, &size); err != nil {
		return "", err
	}
	if size == 0 || size > 1<<20 || int64(size) > end {
		return "", nil
	}
	signature := make([]byte, size)
	if _, err := f.ReadAt(signature, end-int64(size)); err != nil {
		return "", err
	}
	if m := raucVersion.FindSubmatch(signature); m != nil {
		return string(m[1]), nil
	}
	return "", nil
}
