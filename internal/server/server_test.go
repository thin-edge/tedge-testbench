package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pin/tftp/v3"

	"github.com/thin-edge/tedge-testbench/internal/flash"
)

const serial = "abcdef0123456789"

type fixture struct {
	*Server
	http, tftp string
}

func start(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.txt"), []byte("the config"), 0o644); err != nil {
		t.Fatal(err)
	}
	web, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	boot, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + web.Addr().String()
	s := New(serial, dir, url)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- s.Run(ctx, web, boot) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	})
	return fixture{s, url, boot.LocalAddr().String()}
}

func (f fixture) bootFile(t *testing.T, name string) (string, error) {
	t.Helper()
	client, err := tftp.NewClient(f.tftp)
	if err != nil {
		t.Fatal(err)
	}
	transfer, err := client.Receive(name, "octet")
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	_, err = transfer.WriteTo(&b)
	return b.String(), err
}

func (f fixture) get(t *testing.T, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(f.http + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func (f fixture) report(t *testing.T, r flash.Result) int {
	t.Helper()
	body, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(f.http+"/result", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

var job = flash.Job{Disk: "/dev/x", Size: 4, ChunkSize: 4, Chunks: []string{"00"}}

func TestBootFilesOnlyWhileArmed(t *testing.T) {
	f := start(t)
	notFound := func(name string) {
		t.Helper()
		if _, err := f.bootFile(t, name); err == nil || !strings.Contains(err.Error(), "code: 1") {
			t.Errorf("%s: err = %v, want the file-not-found code", name, err)
		}
	}
	notFound("config.txt")

	f.Arm(job, "")
	for _, name := range []string{"config.txt", "23456789/config.txt"} {
		if got, err := f.bootFile(t, name); err != nil || got != "the config" {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	if got, err := f.bootFile(t, "23456789/cmdline.txt"); err != nil || !strings.Contains(got, "testbench.host="+f.http) {
		t.Errorf("cmdline.txt = %q, %v", got, err)
	}
	notFound("99999999/config.txt")
	notFound("missing")
	notFound("../server_test.go")

	f.Disarm()
	notFound("config.txt")
}

func TestJobOnlyForConfiguredSerial(t *testing.T) {
	f := start(t)
	if code, _ := f.get(t, "/job?serial="+serial); code != http.StatusNotFound {
		t.Errorf("unarmed: status %d", code)
	}
	f.Arm(job, "")
	if code, _ := f.get(t, "/job?serial=1111111111111111"); code != http.StatusForbidden {
		t.Errorf("other device: status %d", code)
	}
	if code, body := f.get(t, "/job?serial="+serial); code != http.StatusOK || !strings.Contains(body, "/dev/x") {
		t.Errorf("status %d, body %s", code, body)
	}
}

func TestDisarmsBeforeAnsweringSuccess(t *testing.T) {
	f := start(t)
	finished := f.Arm(job, "")
	if code := f.report(t, flash.Result{Serial: "1111111111111111"}); code != http.StatusConflict {
		t.Errorf("other device: status %d", code)
	}
	if code := f.report(t, flash.Result{Serial: serial, Written: 4}); code != http.StatusNoContent {
		t.Errorf("status %d", code)
	}
	if j, _ := f.armed(); j != nil {
		t.Error("still armed after success")
	}
	if r := <-finished; r.Written != 4 || r.Error != "" {
		t.Errorf("result %+v", r)
	}
}

func TestGivesUpAfterRepeatedFailures(t *testing.T) {
	f := start(t)
	finished := f.Arm(job, "")
	for i := range maxFailures {
		if j, _ := f.armed(); j == nil {
			t.Fatalf("disarmed after %d failures", i)
		}
		f.report(t, flash.Result{Serial: serial, Error: "bad card"})
	}
	if r := <-finished; !strings.Contains(r.Error, "bad card") {
		t.Errorf("result %+v", r)
	}
}

func TestBundleSupportsRanges(t *testing.T) {
	f := start(t)
	file := filepath.Join(t.TempDir(), "update.raucb")
	if err := os.WriteFile(file, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	address := f.ServeBundle(file)
	f.ServeBundle(file + "-other") // The first one stays available
	req, _ := http.NewRequest(http.MethodGet, address, nil)
	req.Header.Set("Range", "bytes=2-4")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusPartialContent || string(body) != "234" {
		t.Errorf("status %d, body %q", resp.StatusCode, body)
	}
	if code, _ := f.get(t, "/bundle/other"); code != http.StatusNotFound {
		t.Errorf("other file: status %d", code)
	}
}

func TestHoldsOnlyOneDownload(t *testing.T) {
	f := start(t)
	file := filepath.Join(t.TempDir(), "update.rugixb")
	if err := os.WriteFile(file, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	address := f.ServeBundle(file)
	held := f.HoldBundles(4)
	resp, err := http.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != "0123" {
		t.Errorf("got %q, %v", got, err)
	}
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the download was not reported")
	}
	// The held download goes no further, but others are complete.
	if code, body := f.get(t, "/bundle/update.rugixb"); code != http.StatusOK || body != "0123456789" {
		t.Errorf("status %d, body %q", code, body)
	}
	rest := make(chan int, 1)
	go func() { n, _ := resp.Body.Read(got); rest <- n }()
	select {
	case n := <-rest:
		t.Errorf("the held download went on with %d bytes", n)
	case <-time.After(50 * time.Millisecond):
	}
	resp.Body.Close()
}
