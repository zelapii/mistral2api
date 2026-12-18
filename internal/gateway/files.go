package gateway

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	maxInlineFiles   = 3
	maxFileSizeBytes = 20 << 20
	maxTotalFileSize = 30 << 20
)

// InlineFile is a file supplied inline in an OpenAI request (data URI only, so
// the gateway never fetches attacker-controlled URLs).
type InlineFile struct {
	Name string
	MIME string
	Type string
	Data []byte
}

// webFileType maps a MIME type to the Le Chat file category
// (FileTypes: image, document, spreadsheet, text, audio).
func webFileType(mime string) string {
	m := strings.ToLower(mime)
	switch {
	case strings.HasPrefix(m, "image/"):
		return "image"
	case strings.HasPrefix(m, "audio/"):
		return "audio"
	case strings.Contains(m, "spreadsheet"), strings.Contains(m, "excel"),
		strings.Contains(m, "csv"), strings.Contains(m, "ods"),
		strings.Contains(m, "officedocument.spreadsheetml"):
		return "spreadsheet"
	case strings.HasPrefix(m, "text/"):
		return "text"
	default:
		return "document"
	}
}

// parseDataURI decodes "data:<mime>;base64,<payload>".
func parseDataURI(uri string) (mime string, data []byte, err error) {
	rest, ok := strings.CutPrefix(uri, "data:")
	if !ok {
		return "", nil, fmt.Errorf("only data: URIs are supported")
	}
	meta, encoded, ok := strings.Cut(rest, ",")
	if !ok {
		return "", nil, fmt.Errorf("malformed data URI")
	}
	mime = strings.Split(meta, ";")[0]
	if mime == "" {
		mime = "application/octet-stream"
	}
	if !strings.Contains(meta, "base64") {
		return "", nil, fmt.Errorf("data URI must be base64 encoded")
	}
	data, err = base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil {
		return "", nil, fmt.Errorf("invalid base64 payload: %w", err)
	}
	return mime, data, nil
}

// ExtractFiles pulls inline files out of OpenAI chat content parts:
// {"type":"file","file":{"filename","file_data"}},
// {"type":"input_file","filename","file_data"} and data-URI image_url parts.
func ExtractFiles(msgs []ChatMessage) ([]InlineFile, error) {
	var files []InlineFile
	total := 0
	add := func(name, uri string) error {
		if uri == "" {
			return nil
		}
		mime, data, err := parseDataURI(uri)
		if err != nil {
			return err
		}
		if len(data) > maxFileSizeBytes {
			return fmt.Errorf("file %q exceeds %d MB", name, maxFileSizeBytes>>20)
		}
		total += len(data)
		if total > maxTotalFileSize {
			return fmt.Errorf("attachments exceed %d MB in total", maxTotalFileSize>>20)
		}
		if len(files) >= maxInlineFiles {
			return fmt.Errorf("at most %d files per request", maxInlineFiles)
		}
		if name == "" {
			name = "file.bin"
		}
		files = append(files, InlineFile{Name: name, MIME: mime, Type: webFileType(mime), Data: data})
		return nil
	}
	for _, m := range msgs {
		var parts []map[string]any
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			switch p["type"] {
			case "file":
				f, _ := p["file"].(map[string]any)
				if err := add(stringOf(f["filename"]), stringOf(f["file_data"])); err != nil {
					return nil, err
				}
			case "input_file":
				uri := stringOf(p["file_data"])
				if uri == "" {
					uri = stringOf(p["file_url"])
				}
				if err := add(stringOf(p["filename"]), uri); err != nil {
					return nil, err
				}
			case "image_url":
				if iu, ok := p["image_url"].(map[string]any); ok {
					if uri := stringOf(iu["url"]); strings.HasPrefix(uri, "data:") {
						if err := add("image", uri); err != nil {
							return nil, err
						}
					}
				}
			}
		}
	}
	return files, nil
}

// jsFile is the file shape handed to the in-page uploader.
type jsFile struct {
	Name string `json:"name"`
	MIME string `json:"mime"`
	Type string `json:"type"`
	Data string `json:"data"`
}

func toJSFiles(files []InlineFile) []jsFile {
	out := make([]jsFile, 0, len(files))
	for _, f := range files {
		out = append(out, jsFile{
			Name: f.Name, MIME: f.MIME, Type: f.Type,
			Data: base64.StdEncoding.EncodeToString(f.Data),
		})
	}
	return out
}
