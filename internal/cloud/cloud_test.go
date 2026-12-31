package cloud

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestReadsTheSessionOfGoC8yCli(t *testing.T) {
	c, err := FromEnv(env(map[string]string{"C8Y_HOST": "https://example.com/", "C8Y_TENANT": "t1", "C8Y_USERNAME": "me", "C8Y_PASSWORD": "pw"}))
	if err != nil || c.Host() != "example.com" || c.auth != "Basic dDEvbWU6cHc=" {
		t.Errorf("client = %+v, %v", c, err)
	}
	c, err = FromEnv(env(map[string]string{"C8Y_HOST": "example.com", "C8Y_TOKEN": "abc", "C8Y_USER": "me", "C8Y_PASSWORD": "pw"}))
	if err != nil || c.URL != "https://example.com" || c.auth != "Bearer abc" {
		t.Errorf("client = %+v, %v", c, err)
	}
	if _, err := FromEnv(env(map[string]string{"C8Y_HOST": "example.com", "C8Y_USER": "me"})); err == nil {
		t.Error("no error without a password")
	}
}

func serve(t *testing.T, handlers map[string]http.HandlerFunc) *Client {
	t.Helper()
	mux := http.NewServeMux()
	for pattern, h := range handlers {
		mux.HandleFunc(pattern, h)
	}
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	c, err := FromEnv(env(map[string]string{"C8Y_HOST": s.URL, "C8Y_TOKEN": "abc"}))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestUploadsTheWholeFileWithItsSize(t *testing.T) {
	content := strings.Repeat("bundle", 100000)
	c := serve(t, map[string]http.HandlerFunc{"POST /inventory/binaries": func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength < int64(len(content)) || r.Header.Get("Authorization") != "Bearer abc" {
			t.Errorf("length %d, headers %v", r.ContentLength, r.Header)
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		got, _ := io.ReadAll(file)
		if string(got) != content || header.Filename != "x.raucb" || !strings.Contains(r.FormValue("object"), `"x.raucb"`) {
			t.Errorf("got %d bytes, name %q, object %q", len(got), header.Filename, r.FormValue("object"))
		}
		fmt.Fprint(w, `{"id":"7"}`)
	}})
	file := filepath.Join(t.TempDir(), "x.raucb")
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	id, address, err := c.UploadBinary(context.Background(), file)
	if err != nil || id != "7" || address != c.URL+"/inventory/binaries/7" {
		t.Errorf("%q, %q, %v", id, address, err)
	}
}

func TestReportsARefusedRegistration(t *testing.T) {
	c := serve(t, map[string]http.HandlerFunc{"POST /devicecontrol/bulkNewDeviceRequests": func(w http.ResponseWriter, r *http.Request) {
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		csv, _ := io.ReadAll(file)
		if !strings.Contains(string(csv), "\npi\tCERTIFICATES\tsecret\t") {
			t.Errorf("csv = %q", csv)
		}
		fmt.Fprint(w, `{"numberOfFailed":1,"failedCreationList":[{"failureReason":"feature is off"}]}`)
	}})
	err := c.Register(context.Background(), "pi", "secret")
	if err == nil || !strings.Contains(err.Error(), "feature is off") || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v", err)
	}
}

func TestUnknownDeviceIsNoError(t *testing.T) {
	c := serve(t, nil)
	if d, err := c.Device(context.Background(), "pi"); d != nil || err != nil {
		t.Errorf("%+v, %v", d, err)
	}
}

func TestCancelsOnlyItsOwnOldOperations(t *testing.T) {
	var ended []string
	c := serve(t, map[string]http.HandlerFunc{
		"GET /devicecontrol/operations": func(w http.ResponseWriter, r *http.Request) {
			if r.FormValue("status") != "PENDING" {
				fmt.Fprint(w, `{"operations":[]}`)
				return
			}
			fmt.Fprintf(w, `{"operations":[{"id":"1","description":%q},{"id":"2","description":"by a user"}]}`, description)
		},
		"PUT /devicecontrol/operations/{id}": func(w http.ResponseWriter, r *http.Request) {
			var op Operation
			if err := json.NewDecoder(r.Body).Decode(&op); err != nil || op.Status != "FAILED" {
				t.Errorf("op = %+v, %v", op, err)
			}
			ended = append(ended, r.PathValue("id"))
		},
	})
	if err := c.CancelOld(context.Background(), "9"); err != nil || fmt.Sprint(ended) != "[1]" {
		t.Errorf("ended %v, %v", ended, err)
	}
}
