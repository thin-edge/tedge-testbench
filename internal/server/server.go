// Package server answers the bootloader (TFTP) and the rescue system (HTTP).
//
// TFTP answers only while a flash job is armed. At all other times it says "file not found", and
// the bootloader moves on to the SD card. Unlike a stopped server, that costs no timeout.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/pin/tftp/v3"

	"github.com/thin-edge/tedge-testbench/internal/flash"
	"github.com/thin-edge/tedge-testbench/internal/rescue"
)

// maxFailures is how often the rescue system may fail before the job is given up.
const maxFailures = 3

// Server holds at most one armed flash job, for one device.
type Server struct {
	serial  string
	bootDir string
	hostURL string

	mu       sync.Mutex
	job      *flash.Job
	rawImage string
	failures int
	finished chan flash.Result
	bundles  map[string]string // by file name
	asked    string            // the device asked for the bundle
	hold     *hold
}

// New returns a server for the Raspberry Pi with the given serial number.
func New(serial, bootDir, hostURL string) *Server {
	return &Server{serial: strings.ToLower(serial), bootDir: bootDir, hostURL: hostURL}
}

// Run serves until the context ends.
func (s *Server) Run(ctx context.Context, httpListener net.Listener, tftpConn net.PacketConn) error {
	web := &http.Server{Handler: s.handler()}
	boot := tftp.NewServer(s.readBootFile, nil)
	errs := make(chan error, 2)
	go func() { errs <- web.Serve(httpListener) }()
	defer web.Close()
	if tftpConn != nil {
		go func() { errs <- boot.Serve(tftpConn) }()
		defer tftpConn.Close()
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-errs:
		return err
	}
}

// Arm offers the job to the device and returns a channel with the final result.
func (s *Server) Arm(job flash.Job, rawImage string) <-chan flash.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.job, s.rawImage, s.failures = &job, rawImage, 0
	s.finished = make(chan flash.Result, 1)
	return s.finished
}

// Disarm withdraws the job, so that the device boots from its SD card again.
func (s *Server) Disarm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.job = nil
}

// ServeBundle offers an update bundle and returns its URL.
func (s *Server) ServeBundle(file string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bundles == nil {
		s.bundles = map[string]string{}
	}
	s.bundles[filepath.Base(file)] = file
	return s.hostURL + "/bundle/" + filepath.Base(file)
}

func (s *Server) armed() (*flash.Job, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.job, s.rawImage
}

var serialPrefix = regexp.MustCompile(`^[0-9a-f]{8}$`)

// readBootFile serves the bootloader. It asks for files in a directory named after the last
// eight digits of its serial number first, and without a directory if that does not exist.
func (s *Server) readBootFile(name string, rf io.ReaderFrom) error {
	if job, _ := s.armed(); job == nil {
		return os.ErrNotExist
	}
	// Some files are optional, so a refusal is normal. Without this line, a device that asks for the
	// wrong files looks the same as one that never asks.
	client := rf.(tftp.OutgoingTransfer).RemoteAddr()
	log.Printf("boot: %s asks for %s", client.IP, name)
	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	if dir, rest, ok := strings.Cut(name, "/"); ok && serialPrefix.MatchString(dir) {
		if !strings.HasSuffix(s.serial, dir) {
			return os.ErrNotExist
		}
		name = rest
	}
	size := rf.(tftp.OutgoingTransfer)
	if name == "cmdline.txt" {
		cmdline := rescue.Cmdline(s.hostURL)
		size.SetSize(int64(len(cmdline)))
		_, err := rf.ReadFrom(strings.NewReader(cmdline))
		return err
	}
	file, err := os.Open(filepath.Join(s.bootDir, filepath.FromSlash(name)))
	if err != nil {
		return os.ErrNotExist
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.IsDir() {
		return os.ErrNotExist
	}
	size.SetSize(info.Size())
	log.Printf("boot: sending %s", name)
	_, err = rf.ReadFrom(file)
	return err
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /job", s.getJob)
	mux.HandleFunc("GET /image", s.getImage)
	mux.HandleFunc("POST /log", s.postLog)
	mux.HandleFunc("POST /result", s.postResult)
	mux.HandleFunc("GET /bundle/{name}", s.getBundle)
	return mux
}

// getJob is the guard against erasing the wrong device: only the configured serial gets a job.
func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	serial := strings.ToLower(r.URL.Query().Get("serial"))
	if serial != s.serial {
		log.Printf("rescue: refused device with serial %q, expected %q", serial, s.serial)
		http.Error(w, "this device is not the one under test", http.StatusForbidden)
		return
	}
	job, _ := s.armed()
	if job == nil {
		http.Error(w, "no flash job", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(job); err != nil {
		log.Printf("rescue: send job: %v", err)
	}
}

func (s *Server) getImage(w http.ResponseWriter, r *http.Request) {
	job, raw := s.armed()
	if job == nil {
		http.Error(w, "no flash job", http.StatusNotFound)
		return
	}
	serveFile(w, r, raw)
}

// hold stops a download at a certain point.
type hold struct {
	left    int64
	reached chan struct{}
}

// HoldBundles lets the device download the given number of bytes, and then nothing more until it closes the
// connection. The channel is closed at that point. Later downloads are complete again.
func (s *Server) HoldBundles(bytes int64) <-chan struct{} {
	h := &hold{left: bytes, reached: make(chan struct{})}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold = h
	return h.reached
}

// heldWriter counts what the device gets, over all requests.
type heldWriter struct {
	http.ResponseWriter
	s    *Server
	hold *hold
	r    *http.Request
}

func (w heldWriter) Write(data []byte) (int, error) {
	w.s.mu.Lock()
	part := data[:min(int64(len(data)), w.hold.left)]
	w.hold.left -= int64(len(part))
	full := w.hold.left == 0
	w.s.mu.Unlock()
	n, err := w.ResponseWriter.Write(part)
	if err != nil || !full {
		return n, err
	}
	http.NewResponseController(w.ResponseWriter).Flush()
	w.s.mu.Lock()
	if w.s.hold == w.hold {
		w.s.hold = nil
		close(w.hold.reached)
	}
	w.s.mu.Unlock()
	<-w.r.Context().Done()
	return n, w.r.Context().Err()
}

func (s *Server) getBundle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	name := r.PathValue("name")
	bundle := s.bundles[name]
	first := s.asked != name
	s.asked = name
	held := s.hold
	s.mu.Unlock()
	if bundle == "" {
		http.NotFound(w, r)
		return
	}
	// RAUC reads a bundle in many small parts.
	if first {
		log.Printf("bundle: the device downloads %s", name)
	}
	if held != nil {
		w = heldWriter{w, s, held, r}
	}
	serveFile(w, r, bundle)
}

// serveFile supports range requests, which RAUC and Rugix need to stream a bundle.
func serveFile(w http.ResponseWriter, r *http.Request, name string) {
	file, err := os.Open(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", info.ModTime(), file)
}

func (s *Server) postLog(w http.ResponseWriter, r *http.Request) {
	line, err := io.ReadAll(io.LimitReader(r.Body, 1<<10))
	if err == nil {
		log.Printf("rescue: %s", strings.TrimSpace(string(line)))
	}
	w.WriteHeader(http.StatusNoContent)
}

// postResult ends the job before it answers. The device reboots after the answer, so it can't
// come back while the job is still armed and flash itself again.
func (s *Server) postResult(w http.ResponseWriter, r *http.Request) {
	var result flash.Result
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&result); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.finish(result); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) finish(result flash.Result) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job == nil || !strings.EqualFold(result.Serial, s.serial) {
		return errors.New("no flash job for this device")
	}
	if result.Error != "" {
		s.failures++
		log.Printf("rescue: attempt %d of %d failed: %s", s.failures, maxFailures, result.Error)
		if s.failures < maxFailures {
			return nil
		}
		result.Error = fmt.Sprintf("gave up after %d attempts: %s", s.failures, result.Error)
	}
	s.job = nil
	s.finished <- result
	return nil
}
