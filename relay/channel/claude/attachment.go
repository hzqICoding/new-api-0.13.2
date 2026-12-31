package claude

import (
	"encoding/base64"
	"errors"
	"io"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/service"
)

// Bare base64 attachments have no media type. Preserve an explicit MIME type
// (including data URLs and detected images) before consulting the filename.
func claudeAttachmentType(filename, contentType string) string {
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || mediaType == "application/octet-stream" {
		return service.GetMimeTypeByExtension(strings.TrimPrefix(path.Ext(filename), "."))
	}
	return mediaType
}

func claudeAttachmentText(data string) (string, error) {
	// Decode straight into the resulting string, without a second full byte slice.
	var text strings.Builder
	text.Grow(base64.StdEncoding.DecodedLen(len(data)))
	if _, err := io.Copy(&text, base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))); err != nil {
		return "", errors.New("invalid text attachment encoding")
	}
	value := text.String()
	if !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
		return "", errors.New("invalid UTF-8 text attachment")
	}
	return value, nil
}
