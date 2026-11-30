package function

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"time"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
)

const (
	// The API refuses a code part over 50 MiB (FUNCTION_CODE_TOO_LARGE).
	maxCodeBytes = 50 << 20
	// A 50 MiB zip does not fit in the 60 seconds every other request gets; the upload sets this deadline on its own
	// context and api.WithDeadline leaves such a request alone.
	uploadTimeout = 10 * time.Minute
)

// CheckCode refuses a zip that cannot be uploaded, before any request: it must be a readable file of 1 byte to 50 MiB.
func CheckCode(filename string) error {
	info, err := os.Stat(filename)
	if err != nil {
		return fmt.Errorf("cannot read the code zip: %w", err)
	}
	switch {
	case info.IsDir():
		return fmt.Errorf("%s is a directory: filename is the zip of the function's code", filename)
	case info.Size() == 0:
		return fmt.Errorf("%s is empty: filename is the zip of the function's code", filename)
	case info.Size() > maxCodeBytes:
		return fmt.Errorf("%s is %d bytes; the API takes a zip of at most %d bytes (50 MiB)", filename, info.Size(), maxCodeBytes)
	}
	return nil
}

// newBoundary is a random multipart boundary. An upload draws it once: every attempt sends the same boundary, so the
// same bytes.
func newBoundary() string { return multipart.NewWriter(io.Discard).Boundary() }

// multipartBody streams the upload (the `config` JSON part, then the `code` zip) through a pipe, so the zip is never
// held in memory. The reader's Close ends the writer. The boundary is the caller's, so a repeated body is
// byte-identical to the first.
func multipartBody(boundary string, config []byte, filename string) (io.ReadCloser, string) {
	reader, writer := io.Pipe()
	form := multipart.NewWriter(writer)
	if err := form.SetBoundary(boundary); err != nil {
		writer.CloseWithError(err)
		return reader, form.FormDataContentType()
	}
	go func() {
		err := writeParts(form, config, filename)
		if err == nil {
			err = form.Close()
		}
		writer.CloseWithError(err)
	}()
	return reader, form.FormDataContentType()
}

func writeParts(form *multipart.Writer, config []byte, filename string) error {
	part, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {mime.FormatMediaType("form-data", map[string]string{"name": "config"})},
		"Content-Type":        {"application/json"},
	})
	if err != nil {
		return err
	}
	if _, err = part.Write(config); err != nil {
		return err
	}
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()
	part, err = form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {mime.FormatMediaType("form-data", map[string]string{"name": "code", "filename": filepath.Base(filename)})},
		"Content-Type":        {"application/zip"},
	})
	if err != nil {
		return err
	}
	_, err = io.Copy(part, file)
	return err
}

// upload sends the zip and the configuration of one version and returns its id. Every send carries one
// Idempotency-Key and one multipart boundary, so an upload whose answer was lost is sent again with the same bytes
// (the control plane's Idempotency middleware signs the raw request and refuses another body under the same key)
// without making a second version.
func upload(ctx context.Context, client *api.ClientWithResponses, sleep func(time.Duration), functionId string, config api.UploadFunctionVersionConfig, filename string) (string, error) {
	configJSON, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	boundary := newBoundary()
	return api.SendCreate(sleep, func(key string) (*string, *http.Response, []byte, error) {
		ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
		defer cancel()
		body, contentType := multipartBody(boundary, configJSON, filename)
		defer body.Close()
		params := &api.TitanInfrastructureEndpointsFunctionUploadFunctionVersionEndpointParams{IdempotencyKey: key}
		response, err := client.TitanInfrastructureEndpointsFunctionUploadFunctionVersionEndpointWithBodyWithResponse(ctx, functionId, params, contentType, body)
		if err != nil {
			return nil, nil, nil, err
		}
		var id *string
		if response.JSON201 != nil {
			id = response.JSON201.VersionId
		}
		return id, response.HTTPResponse, response.Body, nil
	})
}
