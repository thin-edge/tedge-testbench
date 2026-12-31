package device

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestForgetsOnlyTheFlashedDevice(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("needs ssh-keygen")
	}
	ctx := context.Background()
	dir := t.TempDir()
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", dir+"/key").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	pub, err := os.ReadFile(dir + "/key.pub")
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Join(strings.Fields(string(pub))[:2], " ")
	file := filepath.Join(dir, "known_hosts")
	lines := "pi.local " + key + "\n10.0.0.2 " + key + "\nother.local " + key + "\n"
	if err := os.WriteFile(file, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, err := Forget(ctx, file, []string{"10.0.0.2", "pi", "pi.local"})
	if err != nil || !slices.Equal(removed, []string{"10.0.0.2", "pi.local"}) {
		t.Errorf("removed = %v, %v", removed, err)
	}
	left, _ := os.ReadFile(file)
	if string(left) != "other.local "+key+"\n" {
		t.Errorf("left:\n%s", left)
	}
	if removed, err := Forget(ctx, filepath.Join(dir, "missing"), []string{"pi"}); removed != nil || err != nil {
		t.Errorf("without a file: %v, %v", removed, err)
	}
}

func TestNamesCoverAddressesAndLocalName(t *testing.T) {
	d := &Device{Target: "root@10.0.0.2", SSH: []string{"sh", "-c", "printf 'rpi4\\n10.0.0.2\\n10.0.0.3\\n-oBad\\n'"}}
	got, err := d.Names(context.Background())
	if want := []string{"10.0.0.2", "rpi4", "rpi4.local", "10.0.0.2", "10.0.0.3"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("names = %v, %v, want %v", got, err, want)
	}
}
