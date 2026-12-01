package common

import (
	"path/filepath"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// NormalizeOpenAIFileData returns the MIME type and raw base64 payload for OpenAI file content.
func NormalizeOpenAIFileData(filename, fallbackMIMEType, fileData string) (mimeType, data string, ok bool) {
	if fileData == "" {
		return "", "", false
	}

	if fallbackMIMEType == "" {
		extension := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
		fallbackMIMEType = misc.MimeTypes[extension]
	}
	const dataURLPrefix = "data:"
	if len(fileData) < len(dataURLPrefix) || !strings.EqualFold(fileData[:len(dataURLPrefix)], dataURLPrefix) {
		if fallbackMIMEType == "" {
			return "", "", false
		}
		return fallbackMIMEType, fileData, true
	}

	metadata, payload, found := strings.Cut(fileData[len(dataURLPrefix):], ",")
	if !found || payload == "" {
		return "", "", false
	}
	fields := strings.Split(metadata, ";")
	mimeType = strings.TrimSpace(fields[0])
	if mimeType == "" {
		return "", "", false
	}
	for _, field := range fields[1:] {
		if strings.EqualFold(strings.TrimSpace(field), "base64") {
			return mimeType, payload, true
		}
	}
	return "", "", false
}

// CodexImageData returns the MIME type and data of a supported generated image.
func CodexImageData(value gjson.Result, format string) (mimeType, data string) {
	if value.Type != gjson.String {
		return "", ""
	}
	data = strings.TrimSpace(value.String())
	if data == "" {
		return "", ""
	}
	format = strings.ToLower(strings.TrimSpace(format))
	switch format {
	case "":
		format = "png"
	case "jpg":
		format = "jpeg"
	case "png", "jpeg", "webp":
	default:
		log.WithField("output_format", format).Warn("Ignoring unsupported Codex image format")
		return "", ""
	}
	return "image/" + format, data
}
