package test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	. "mistral2api/internal/gateway"
)

func dataURI(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func fileMessage(t *testing.T, part map[string]any) ChatMessage {
	t.Helper()
	content := []any{
		map[string]any{"type": "text", "text": "ringkas file ini"},
		part,
	}
	raw, err := json.Marshal(content)
	if err != nil {
		t.Fatal(err)
	}
	return ChatMessage{Role: "user", Content: raw}
}

func TestExtractFiles(t *testing.T) {
	pdf := []byte("%PDF-1.4 fake")
	msgs := []ChatMessage{
		fileMessage(t, map[string]any{"type": "file", "file": map[string]any{
			"filename": "notes.pdf", "file_data": dataURI("application/pdf", pdf),
		}}),
		fileMessage(t, map[string]any{"type": "input_file",
			"filename": "rows.csv", "file_data": dataURI("text/csv", []byte("a,b\n1,2"))}),
		fileMessage(t, map[string]any{"type": "image_url", "image_url": map[string]any{
			"url": dataURI("image/png", []byte{0x89, 0x50, 0x4e, 0x47}),
		}}),
	}
	files, err := ExtractFiles(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("files = %d", len(files))
	}
	if files[0].Name != "notes.pdf" || files[0].MIME != "application/pdf" || files[0].Type != "document" {
		t.Fatalf("file 0 = %#v", files[0])
	}
	if files[1].Type != "spreadsheet" {
		t.Fatalf("csv should be a spreadsheet: %#v", files[1])
	}
	if files[2].Type != "image" || files[2].Name != "image" {
		t.Fatalf("image = %#v", files[2])
	}

	_, err = ExtractFiles([]ChatMessage{fileMessage(t, map[string]any{"type": "file", "file": map[string]any{
		"filename": "x.pdf", "file_data": "https://example.com/x.pdf",
	}})})
	if err == nil {
		t.Fatal("remote URLs must be rejected")
	}

	_, err = ExtractFiles([]ChatMessage{fileMessage(t, map[string]any{"type": "file", "file": map[string]any{
		"filename": "x.pdf", "file_data": "data:application/pdf;base64,@@@notbase64@@@",
	}})})
	if err == nil {
		t.Fatal("invalid base64 must be rejected")
	}

	var tooMany []ChatMessage
	for i := 0; i < 4; i++ {
		tooMany = append(tooMany, fileMessage(t, map[string]any{"type": "file", "file": map[string]any{
			"filename": fmt.Sprintf("f%d.txt", i), "file_data": dataURI("text/plain", []byte("x")),
		}}))
	}
	if _, err := ExtractFiles(tooMany); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("expected file-count error, got %v", err)
	}
}

func TestChatPassesFilesUpstream(t *testing.T) {
	up := &fakeUpstream{events: []Event{{Kind: "delta", Text: "ok"}}}
	_, ts, _ := newTestServer(t, up, 1)
	body := fmt.Sprintf(`{"model":"mistral-small-latest","messages":[{"role":"user","content":[{"type":"text","text":"ringkas"},{"type":"file","file":{"filename":"a.pdf","file_data":%q}}]}]}`,
		dataURI("application/pdf", []byte("%PDF")))
	resp := postChat(t, ts, "testkey", body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if len(up.last.Files) != 1 || up.last.Files[0].Name != "a.pdf" || up.last.Files[0].Type != "document" {
		t.Fatalf("files not forwarded: %#v", up.last.Files)
	}
}
