package function

import (
	"bytes"
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
)

func writeFile(t *testing.T, size int64, content []byte) string {
	path := filepath.Join(t.TempDir(), "code.zip")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if content != nil {
		file.Write(content)
	} else if err = file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	return path
}

// titan-ops features/ovc-function/design.md#code-limits: a zip is at most 50 MiB.
func TestCheckCode_50MiBPasses_OneByteMoreIsRefused_EmptyAndMissingToo(t *testing.T) {
	if err := CheckCode(writeFile(t, 50<<20, nil)); err != nil {
		t.Errorf("exactly 50 MiB refused: %v", err)
	}
	if err := CheckCode(writeFile(t, 50<<20+1, nil)); err == nil || !strings.Contains(err.Error(), "52428801 bytes") {
		t.Errorf("50 MiB + 1: %v", err)
	}
	if err := CheckCode(writeFile(t, 0, nil)); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty: %v", err)
	}
	if err := CheckCode(filepath.Join(t.TempDir(), "nothing.zip")); err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Errorf("missing: %v", err)
	}
	if err := CheckCode(t.TempDir()); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("directory: %v", err)
	}
}

// The body is the config part (JSON), then the code part with the zip's bytes, in the multipart form the API reads.
func TestMultipartBody_IsTheConfigPartThenTheCodePart(t *testing.T) {
	code := bytes.Repeat([]byte{0x50, 0x4b, 0x03, 0x04, 0x00, 0xff}, 100000) // 600 kB, binary
	path := writeFile(t, 0, code)
	body, contentType := multipartBody(newBoundary(), []byte(`{"runtime":"go"}`), path)
	defer body.Close()
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" {
		t.Fatalf("content type %q: %v", contentType, err)
	}
	reader := multipart.NewReader(body, params["boundary"])
	type part struct{ name, kind, filename, content string }
	var parts []part
	for {
		p, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		content, _ := io.ReadAll(p)
		parts = append(parts, part{p.FormName(), p.Header.Get("Content-Type"), p.FileName(), string(content)})
	}
	if len(parts) != 2 ||
		parts[0] != (part{"config", "application/json", "", `{"runtime":"go"}`}) ||
		parts[1].name != "code" || parts[1].kind != "application/zip" || parts[1].filename != "code.zip" || parts[1].content != string(code) {
		t.Fatalf("parts = %v", parts)
	}
}

// A reader that stops early (the server answered 413 before reading it all) must not leave the writer blocked.
func TestMultipartBody_ClosedEarly_EndsTheWriter(t *testing.T) {
	path := writeFile(t, 8<<20, nil)
	body, _ := multipartBody(newBoundary(), []byte(`{}`), path)
	buffer := make([]byte, 10)
	if _, err := body.Read(buffer); err != nil {
		t.Fatal(err)
	}
	body.Close()
	// The writer goroutine ends on the closed pipe; reading after the close fails instead of blocking.
	if _, err := io.Copy(io.Discard, body); err == nil {
		t.Fatal("a read after Close succeeded")
	}
}

// An upload whose answer was lost (502) is sent again with the same Idempotency-Key and the whole zip again; and it
// is not cut off by the deadline every other request gets: a client whose transport allows 100 ms still finishes an
// upload that takes 300 ms, because the upload sets its own deadline.
func TestUpload_LostAnswerIsSentAgainWithTheSameKey_AndOutlastsTheDefaultDeadline(t *testing.T) {
	code := bytes.Repeat([]byte("zip"), 1000)
	var keys []string
	var received [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		reader, err := r.MultipartReader()
		if err != nil {
			t.Error(err)
			return
		}
		for {
			p, err := reader.NextPart()
			if err != nil {
				break
			}
			content, _ := io.ReadAll(p)
			if p.FormName() == "code" {
				received = append(received, content)
			}
		}
		time.Sleep(300 * time.Millisecond)
		if len(keys) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"versionId":"v1"}`))
	}))
	defer server.Close()
	client, err := api.New(server.URL, "ovc_token", "test", &http.Client{Transport: api.WithDeadline(http.DefaultTransport, 100*time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}

	id, err := upload(context.Background(), client, func(time.Duration) {}, "fn", api.UploadFunctionVersionConfig{}, writeFile(t, 0, code))

	if err != nil || id != "v1" {
		t.Fatalf("id = %q, err = %v", id, err)
	}
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("keys = %v", keys)
	}
	if len(received) != 2 || !bytes.Equal(received[0], code) || !bytes.Equal(received[1], code) {
		t.Fatalf("the zip did not arrive whole both times")
	}
}

// A send again carries the very same bytes: the control plane's Idempotency middleware signs the raw request, so a
// body with another multipart boundary answers IDEMPOTENCY_KEY_REUSED instead of the first answer.
func TestUpload_EveryAttemptSendsByteIdenticalBytes(t *testing.T) {
	code := bytes.Repeat([]byte("zip"), 1000)
	var bodies [][]byte
	var types []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, raw)
		types = append(types, r.Header.Get("Content-Type"))
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"versionId":"v1"}`))
	}))
	defer server.Close()
	client, err := api.New(server.URL, "ovc_token", "test", &http.Client{})
	if err != nil {
		t.Fatal(err)
	}

	id, err := upload(context.Background(), client, func(time.Duration) {}, "fn", api.UploadFunctionVersionConfig{}, writeFile(t, 0, code))

	if err != nil || id != "v1" {
		t.Fatalf("id = %q, err = %v", id, err)
	}
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) || types[0] != types[1] {
		t.Fatalf("the attempts differ: %d bodies, content types %q", len(bodies), types)
	}
}
