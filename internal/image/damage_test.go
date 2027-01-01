package image

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestDamageHitsEveryBlockButTheEnds(t *testing.T) {
	for name, tc := range map[string]struct{ size, intact int }{
		"large":              {10<<20 + 123, 1 << 20},
		"small":              {64 << 10, 16 << 10},
		"multiple of buffer": {8 << 20, 1 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			from, to := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
			old := bytes.Repeat([]byte{7}, tc.size)
			if err := os.WriteFile(from, old, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := Damage(from, to); err != nil {
				t.Fatal(err)
			}
			now, err := os.ReadFile(to)
			if err != nil || len(now) != tc.size {
				t.Fatalf("%d bytes, %v", len(now), err)
			}
			end := tc.size - tc.intact
			if !bytes.Equal(now[:tc.intact], old[:tc.intact]) || !bytes.Equal(now[end:], old[end:]) {
				t.Error("the start or the end changed")
			}
			for at := tc.intact; at+4096 <= end; at += 4096 {
				if bytes.Equal(now[at:at+4096], old[at:at+4096]) {
					t.Fatalf("block at %d is intact", at)
				}
			}
		})
	}
}
