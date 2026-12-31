package image

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestReadsTheVersionOfARaucBundle(t *testing.T) {
	signature := "\x30\x82binary[update]\ncompatible=x\nversion=1.1.0-rc1\n\n[bundle]\nformat=verity\n\x00\x01"
	bundle := append([]byte("version=9.9.9\n payload"), signature...)
	bundle = binary.BigEndian.AppendUint64(bundle, uint64(len(signature)))
	for name, tc := range map[string]struct {
		data []byte
		want string
	}{
		"rauc":  {bundle, "1.1.0-rc1"},
		"other": {[]byte("version=1.0.0\nsome other format"), ""},
		"tiny":  {[]byte("x"), ""},
	} {
		file := filepath.Join(t.TempDir(), "bundle")
		if err := os.WriteFile(file, tc.data, 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := BundleVersion(file); err != nil || got != tc.want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, tc.want)
		}
	}
}
