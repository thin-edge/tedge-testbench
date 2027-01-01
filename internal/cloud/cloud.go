// Package cloud is a small client for the parts of the Cumulocity API that a firmware test needs.
package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Client talks to one tenant.
type Client struct {
	URL  string // https://example.cumulocity.com
	auth string
}

// FromEnv reads the variables that go-c8y-cli sets for its active session.
func FromEnv(getenv func(string) string) (*Client, error) {
	host := strings.TrimRight(getenv("C8Y_HOST"), "/")
	user := getenv("C8Y_USER")
	if user == "" {
		user = getenv("C8Y_USERNAME")
	}
	token, password := getenv("C8Y_TOKEN"), getenv("C8Y_PASSWORD")
	if host == "" || (token == "" && (user == "" || password == "")) {
		return nil, errors.New("set C8Y_HOST and C8Y_TOKEN, or C8Y_HOST, C8Y_USER and C8Y_PASSWORD, for example with \"set-session\" of go-c8y-cli")
	}
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}
	u, err := url.Parse(host)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("C8Y_HOST is not an address: %q", host)
	}
	c := &Client{URL: u.Scheme + "://" + u.Host}
	if token != "" {
		c.auth = "Bearer " + token
		return c, nil
	}
	if tenant := getenv("C8Y_TENANT"); tenant != "" && !strings.Contains(user, "/") {
		user = tenant + "/" + user
	}
	r := &http.Request{Header: http.Header{}}
	r.SetBasicAuth(user, password)
	c.auth = r.Header.Get("Authorization")
	return c, nil
}

// Host is the name that devices connect to.
func (c *Client) Host() string {
	u, err := url.Parse(c.URL)
	if err != nil {
		return ""
	}
	return u.Host
}

type statusError struct {
	status int
	text   string
}

func (e *statusError) Error() string { return e.text }

func isNotFound(err error) bool {
	var s *statusError
	return errors.As(err, &s) && s.status == http.StatusNotFound
}

func (c *Client) send(ctx context.Context, method, path, contentType string, body io.Reader, size int64, into any) error {
	r, err := http.NewRequestWithContext(ctx, method, c.URL+path, body)
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", c.auth)
	r.Header.Set("Accept", "application/json")
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
		r.ContentLength = size
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		text, _ := io.ReadAll(io.LimitReader(res.Body, 500)) // Only adds details to the error
		return &statusError{res.StatusCode, fmt.Sprintf("%s %s: %s: %s", method, path, res.Status, bytes.TrimSpace(text))}
	}
	if into == nil {
		return nil
	}
	if err := json.NewDecoder(res.Body).Decode(into); err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	return nil
}

func (c *Client) json(ctx context.Context, method, path string, body, into any) error {
	if body == nil {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return c.send(ctx, method, path, "", nil, 0, into)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return c.send(ctx, method, path, "application/json", bytes.NewReader(data), int64(len(data)), into)
}

// upload sends a multipart form that ends with a file, without reading the file into memory.
func (c *Client) upload(ctx context.Context, path string, fields map[string]string, name string, file io.Reader, size int64, into any) error {
	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	for key, value := range fields {
		if err := w.WriteField(key, value); err != nil {
			return err
		}
	}
	if _, err := w.CreateFormFile("file", name); err != nil {
		return err
	}
	head := form.Len()
	if err := w.Close(); err != nil {
		return err
	}
	data := form.Bytes()
	body := io.MultiReader(bytes.NewReader(data[:head]), file, bytes.NewReader(data[head:]))
	return c.send(ctx, http.MethodPost, path, w.FormDataContentType(), body, int64(len(data))+size, into)
}

// Register lets a device enroll with a one-time password. The tenant issues its certificate, so it
// needs the certificate authority of Cumulocity. A known device can be registered again.
func (c *Client) Register(ctx context.Context, id, password string) error {
	for _, s := range []string{id, password} {
		if s == "" || strings.ContainsAny(s, "\t\r\n\"") {
			return fmt.Errorf("can't register device %q: the id or the password has unusable characters", id)
		}
	}
	csv := "ID\tAUTH_TYPE\tENROLLMENT_OTP\tNAME\tTYPE\tIDTYPE\tcom_cumulocity_model_Agent.active\n" +
		id + "\tCERTIFICATES\t" + password + "\t" + id + "\ttestbench\tc8y_Serial\ttrue\n"
	var result struct {
		Failed int `json:"numberOfFailed"`
		List   []struct {
			Reason string `json:"failureReason"`
		} `json:"failedCreationList"`
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := c.upload(ctx, "/devicecontrol/bulkNewDeviceRequests", nil, "devices.csv", strings.NewReader(csv), int64(len(csv)), &result)
	if err != nil {
		return fmt.Errorf("register device %s: %w", id, err)
	}
	if result.Failed > 0 {
		reason := "no reason given"
		if len(result.List) > 0 {
			reason = result.List[0].Reason
		}
		return fmt.Errorf("register device %s: %s", id, reason)
	}
	return nil
}

// Device is what the inventory knows about a device.
type Device struct {
	ID        string   `json:"id"`
	Supported []string `json:"c8y_SupportedOperations"`
	Firmware  struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"c8y_Firmware"`
}

// Device looks a device up. It returns nil if the tenant doesn't know it yet.
func (c *Client) Device(ctx context.Context, externalID string) (*Device, error) {
	var identity struct {
		ManagedObject struct {
			ID string `json:"id"`
		} `json:"managedObject"`
	}
	err := c.json(ctx, http.MethodGet, "/identity/externalIds/c8y_Serial/"+url.PathEscape(externalID), nil, &identity)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var d Device
	err = c.json(ctx, http.MethodGet, "/inventory/managedObjects/"+url.PathEscape(identity.ManagedObject.ID), nil, &d)
	return &d, err
}

// UploadBinary stores a file and returns its id and address.
func (c *Client) UploadBinary(ctx context.Context, file string) (id, address string, err error) {
	f, err := os.Open(file)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", "", err
	}
	name := filepath.Base(file)
	object, err := json.Marshal(map[string]string{"name": name, "type": "application/octet-stream"})
	if err != nil {
		return "", "", err
	}
	var result struct {
		ID string `json:"id"`
	}
	if err := c.upload(ctx, "/inventory/binaries", map[string]string{"object": string(object)}, name, f, info.Size(), &result); err != nil {
		return "", "", fmt.Errorf("upload %s: %w", name, err)
	}
	if result.ID == "" {
		return "", "", fmt.Errorf("upload %s: Cumulocity gave it no id", name)
	}
	return result.ID, c.URL + "/inventory/binaries/" + result.ID, nil
}

// DeleteBinary removes an uploaded file.
func (c *Client) DeleteBinary(ctx context.Context, id string) error {
	return c.json(ctx, http.MethodDelete, "/inventory/binaries/"+url.PathEscape(id), nil, nil)
}

// Operation is a firmware update that the tenant asks the device for.
type Operation struct {
	ID            string    `json:"id,omitempty"`
	DeviceID      string    `json:"deviceId,omitempty"`
	Description   string    `json:"description,omitempty"`
	Status        string    `json:"status,omitempty"`
	FailureReason string    `json:"failureReason,omitempty"`
	Firmware      *Firmware `json:"c8y_Firmware,omitempty"`
}

// Firmware names the image of an update.
type Firmware struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	URL     string `json:"url"`
}

// description marks the operations of testbench.
const description = "testbench: firmware update test"

// Update asks a device to install a firmware.
func (c *Client) Update(ctx context.Context, deviceID string, f Firmware) (Operation, error) {
	var op Operation
	err := c.json(ctx, http.MethodPost, "/devicecontrol/operations",
		Operation{DeviceID: deviceID, Description: description, Firmware: &f}, &op)
	return op, err
}

// Operation reads the progress of an operation.
func (c *Client) Operation(ctx context.Context, id string) (Operation, error) {
	var op Operation
	err := c.json(ctx, http.MethodGet, "/devicecontrol/operations/"+url.PathEscape(id), nil, &op)
	return op, err
}

// CancelOld ends what interrupted tests left open. Otherwise a freshly flashed device would start
// with an old update. Operations of others are left alone.
func (c *Client) CancelOld(ctx context.Context, deviceID string) error {
	for _, status := range []string{"PENDING", "EXECUTING"} {
		var list struct {
			Operations []Operation `json:"operations"`
		}
		query := url.Values{"deviceId": {deviceID}, "status": {status}, "pageSize": {"100"}}
		if err := c.json(ctx, http.MethodGet, "/devicecontrol/operations?"+query.Encode(), nil, &list); err != nil {
			return err
		}
		for _, op := range list.Operations {
			if op.Description != description {
				continue
			}
			end := Operation{Status: "FAILED", FailureReason: "the test was interrupted"}
			if err := c.json(ctx, http.MethodPut, "/devicecontrol/operations/"+url.PathEscape(op.ID), end, nil); err != nil {
				return err
			}
		}
	}
	return nil
}
