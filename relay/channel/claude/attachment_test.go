package claude

import (
	"encoding/base64"
	"testing"

	"github.com/QuantumNous/new-api/dto"
	"github.com/stretchr/testify/require"
)

func TestClaudeAttachmentTypeAndOrder(t *testing.T) {
	text := "alpha\n中文"
	enc := base64.StdEncoding.EncodeToString([]byte(text))
	file := func(name, data string) dto.MediaContent {
		return dto.MediaContent{Type: dto.ContentTypeFile, File: &dto.MessageFile{FileName: name, FileData: data}}
	}
	result, err := RequestOpenAI2ClaudeMessage(nil, dto.GeneralOpenAIRequest{Model: "claude-3-5-sonnet", Messages: []dto.Message{{Role: "user", Content: []any{
		file("report.PDF", "JVBERi0xLjQK"),
		file("unknown.bin", "QUJD"),
		file("notes.TXT", enc),
		file("misleading.pdf", "data:text/plain;charset=utf-8;base64,"+enc),
		file("untitled", "data:application/pdf;base64,JVBERi0xLjQK"),
		file("image.png", "data:image/png;base64,AA=="),
		dto.MediaContent{Type: dto.ContentTypeText, Text: "end"},
	}}}})
	require.NoError(t, err)
	require.Len(t, result.Messages, 1)
	content, ok := result.Messages[0].Content.([]dto.ClaudeMediaMessage)
	require.True(t, ok)
	require.Len(t, content, 6)
	for i, part := range []string{"document", "text", "text", "document", "image", "text"} {
		require.Equal(t, part, content[i].Type)
	}
	require.Equal(t, text, *content[1].Text)
	require.Equal(t, text, *content[2].Text)
	require.Equal(t, "application/pdf", content[3].Source.MediaType)
	require.Equal(t, "image/png", content[4].Source.MediaType)
	require.Equal(t, "end", *content[5].Text)
}

func TestClaudeAttachmentTextRejectsBinaryWithoutEcho(t *testing.T) {
	for _, data := range []string{"//4=", "AA==", "bad*encoding"} {
		got, err := claudeAttachmentText(data)
		require.Error(t, err)
		require.Empty(t, got)
		require.NotContains(t, err.Error(), data)
	}
}
